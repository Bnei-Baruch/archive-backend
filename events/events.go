package events

import (
	"encoding/json"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"time"

	log "github.com/Sirupsen/logrus"
	"github.com/nats-io/stan.go"
	"github.com/spf13/viper"

	"github.com/Bnei-Baruch/archive-backend/common"
	"github.com/Bnei-Baruch/archive-backend/es"
	"github.com/Bnei-Baruch/archive-backend/utils"
)

var indexer *es.Indexer
var indexerQueue WorkQueue

func shutDown(signalChan chan os.Signal, closeNats func(), indexerQueue WorkQueue, cleanupDone chan bool) {
	for _ = range signalChan {
		log.Info("Shutting down...")

		log.Info("Closing connection to nats")
		// Do not unsubscribe a durable on exit, except if asked to.
		closeNats()

		log.Info("Closing indexer queue")
		indexerQueue.Close()

		cleanupDone <- true
	}
}

func RunListener() {
	log.SetLevel(log.InfoLevel)

	var err error

	log.Info("Initialize data stores")
	common.Init()
	defer common.Shutdown()

	// The indexer must be ready before we subscribe: a durable subscription replays the backlog at once.
	log.Info("Initialize search engine indexer")
	esc, err := common.ESC.GetClient()
	if err != nil {
		log.Fatalf("Elastic is not available in RunListener():  %+v", err)
	}
	if viper.GetBool("server.fake-indexer") {
		indexer, err = es.MakeFakeIndexer(common.DB, esc)
		utils.Must(err)
	} else {
		err, date := es.ProdIndexDate(esc)
		utils.Must(err)
		indexer, err = es.MakeProdIndexer(date, common.DB, esc)
		utils.Must(err)
	}

	log.Info("Initialize indexer queue")
	indexerQueue = new(IndexerQueue)
	indexerQueue.Init()

	closeNats := subscribe(msgHandler)

	// wait for kill
	signalChan := make(chan os.Signal, 1)
	cleanupDone := make(chan bool)
	signal.Notify(signalChan, os.Interrupt)
	go func() { shutDown(signalChan, closeNats, indexerQueue, cleanupDone) }()

	log.Info("Press Ctrl+C to terminate")
	<-cleanupDone
}

// subscribe connects to nats and subscribes the handler. When the connection is lost
// (e.g. nats restarted), it reconnects and resubscribes with the same durable name.
// Returns a function that closes the connection.
//
// TODO: NATS Streaming (STAN) is deprecated and no longer supported.
// Migrate to NATS JetStream (or a similar durable log, e.g. a Postgres outbox)
// together with mdb and feed-api. JetStream's nats.go client reconnects on its own,
// so this manual reconnect loop can then be removed.
func subscribe(handler stan.MsgHandler) func() {
	log.Info("Initialize connection to nats")
	natsURL := viper.GetString("nats.url")
	natsClientID := viper.GetString("nats.client-id")
	natsClusterID := viper.GetString("nats.cluster-id")
	natsSubject := viper.GetString("nats.subject")

	var startOpt stan.SubscriptionOption
	if viper.GetBool("nats.durable") {
		startOpt = stan.DurableName(viper.GetString("nats.durable-name"))
	} else {
		startOpt = stan.DeliverAllAvailable()
	}

	var scMutex sync.Mutex
	var sc stan.Conn
	closed := false
	var connect func() error
	connect = func() error {
		scMutex.Lock()
		defer scMutex.Unlock()
		if closed { // shut down while reconnecting: stop
			return nil
		}
		conn, err := stan.Connect(natsClusterID, natsClientID, stan.NatsURL(natsURL),
			stan.Pings(10, 6), // Connection is lost after ~1 minute without nats.
			stan.SetConnectionLostHandler(func(_ stan.Conn, reason error) {
				log.Errorf("Nats connection lost: %v. Reconnecting.", reason)
				for err := connect(); err != nil; err = connect() {
					log.Errorf("Nats reconnect failed: %v", err)
					time.Sleep(10 * time.Second)
				}
			}))
		if err != nil {
			return err
		}
		log.Info("Subscribing to nats subject")
		if _, err = conn.Subscribe(natsSubject, handler, startOpt, stan.SetManualAckMode()); err != nil {
			conn.Close()
			return err
		}
		sc = conn
		return nil
	}
	utils.Must(connect())

	return func() {
		scMutex.Lock()
		defer scMutex.Unlock()
		closed = true
		sc.Close()
	}
}

// Data struct for unmarshaling data from nats
type Data struct {
	ID                  string                 `json:"id"`
	Type                string                 `json:"type"`
	ReplicationLocation string                 `json:"rloc"`
	Payload             map[string]interface{} `json:"payload"`
}

type MessageHandler func(d Data)

var messageHandlers = map[string]MessageHandler{
	E_COLLECTION_CREATE:               CollectionCreate,
	E_COLLECTION_DELETE:               CollectionDelete,
	E_COLLECTION_UPDATE:               CollectionUpdate,
	E_COLLECTION_PUBLISHED_CHANGE:     CollectionPublishedChange,
	E_COLLECTION_CONTENT_UNITS_CHANGE: CollectionContentUnitsChange,

	E_CONTENT_UNIT_CREATE:             ContentUnitCreate,
	E_CONTENT_UNIT_DELETE:             ContentUnitDelete,
	E_CONTENT_UNIT_UPDATE:             ContentUnitUpdate,
	E_CONTENT_UNIT_PUBLISHED_CHANGE:   ContentUnitPublishedChange,
	E_CONTENT_UNIT_DERIVATIVES_CHANGE: ContentUnitDerivativesChange,
	E_CONTENT_UNIT_SOURCES_CHANGE:     ContentUnitSourcesChange,
	E_CONTENT_UNIT_TAGS_CHANGE:        ContentUnitTagsChange,
	E_CONTENT_UNIT_PERSONS_CHANGE:     ContentUnitPersonsChange,
	E_CONTENT_UNIT_PUBLISHERS_CHANGE:  ContentUnitPublishersChange,

	E_FILE_PUBLISHED: FilePublished,
	E_FILE_REPLACE:   FileReplace,
	E_FILE_INSERT:    FileInsert,
	E_FILE_UPDATE:    FileUpdate,
	E_FILE_REMOVE:    FileUpdate,

	E_SOURCE_CREATE: SourceCreate,
	E_SOURCE_UPDATE: SourceUpdate,

	E_TAG_CREATE: TagCreate,
	E_TAG_UPDATE: TagUpdate,

	E_PERSON_CREATE: PersonCreate,
	E_PERSON_DELETE: PersonDelete,
	E_PERSON_UPDATE: PersonUpdate,

	E_PUBLISHER_CREATE: PublisherCreate,
	E_PUBLISHER_UPDATE: PublisherUpdate,

	E_BLOG_POST_CREATE: BlogPostCreate,
	E_BLOG_POST_UPDATE: BlogPostUpdate,
	E_BLOG_POST_DELETE: BlogPostDelete,

	E_TWEET_CREATE: TweetCreate,
	E_TWEET_UPDATE: TweetUpdate,
	E_TWEET_DELETE: TweetDelete,
}

// msgHandler checks message type and calls "eventHandler"
func msgHandler(msg *stan.Msg) {
	// don't panic !
	defer func() {
		if rval := recover(); rval != nil {
			log.Errorf("msgHandler panic: %v while handling %v", rval, msg)
			debug.PrintStack()
		}
	}()

	var d Data
	err := json.Unmarshal(msg.Data, &d)
	if err != nil {
		log.Errorf("json.Unmarshal error: %s\n", err)
	}

	handler, ok := messageHandlers[d.Type]
	if !ok {
		log.Errorf("Unknown event type: %v", d)

		// Acknowledge the message so we won't stuck on it
		msg.Ack()
	}

	if d.ReplicationLocation != "" {
		log.Infof("Replication location: %s", d.ReplicationLocation)
		var synced bool
		err := common.DB.QueryRow("SELECT pg_last_wal_replay_lsn() >= $1", d.ReplicationLocation).Scan(&synced)
		if err != nil {
			log.Errorf("Check replica is synced: %+v", err)
			return
		}

		if !synced {
			log.Infof("Replica not synced: %s", d.ReplicationLocation)
			// sleep maybe ?
			//time.Sleep(500 * time.Millisecond)
			return
		}
	}

	// Acknowledge the message
	msg.Ack()

	log.Infof("Handling %+v", d)
	handler(d)
}
