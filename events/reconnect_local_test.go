//go:build localnats
// +build localnats

package events

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/stan.go"
	"github.com/spf13/viper"
)

// Needs a local nats-streaming container with a file store (as in prod; a memory store loses the durable
// on restart), named in STAN_CONTAINER, on 127.0.0.1:24222:
// docker run -d --name stan_events-nats-reconnect -p 24222:4222 nats-streaming:0.25.6 -cid test-cluster -store file -dir /data
func TestReconnectAfterNatsRestart(t *testing.T) {
	if os.Getenv("STAN_CONTAINER") == "" {
		t.Skip("STAN_CONTAINER not set")
	}
	const url = "nats://127.0.0.1:24222"
	viper.Set("nats.url", url)
	viper.Set("nats.client-id", "archive-events-test")
	viper.Set("nats.cluster-id", "test-cluster")
	viper.Set("nats.subject", "mdb2")
	viper.Set("nats.durable", true)
	viper.Set("nats.durable-name", "archive-events-test")

	var mu sync.Mutex
	got := map[string]bool{}
	closeNats := subscribe(func(msg *stan.Msg) {
		mu.Lock()
		got[string(msg.Data)] = true
		mu.Unlock()
		msg.Ack()
	})
	defer closeNats()

	publish := func(data string) error {
		pc, err := stan.Connect("test-cluster", "publisher", stan.NatsURL(url))
		if err != nil {
			return err
		}
		defer pc.Close()
		return pc.Publish("mdb2", []byte(data))
	}
	received := func(data string, d time.Duration) bool {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			mu.Lock()
			ok := got[data]
			mu.Unlock()
			if ok {
				return true
			}
		}
		return false
	}

	if err := publish("before"); err != nil || !received("before", 5*time.Second) {
		t.Fatalf("before restart: not received (%v)", err)
	}
	// The outage must exceed the ping limit (~1 min) so the connection-lost handler fires,
	// and the old client's ~2 min of retries so the test fails without the fix.
	outage, err := time.ParseDuration(os.Getenv("OUTAGE"))
	if err != nil {
		outage = 3 * time.Minute
	}
	start := time.Now()
	docker := func(cmd string) {
		if out, err := exec.Command("docker", cmd, os.Getenv("STAN_CONTAINER")).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", cmd, err, out)
		}
	}
	docker("stop")
	time.Sleep(outage)
	docker("start")
	// Published while the listener is still disconnected: a file store keeps it for the durable.
	for err := publish("gap"); err != nil; err = publish("gap") {
		time.Sleep(time.Second)
	}
	for i := 0; ; i++ {
		s := strconv.Itoa(i)
		if publish(s) == nil && received(s, 5*time.Second) {
			break
		}
		if time.Since(start) > outage+150*time.Second {
			t.Fatal("delivery did not resume after nats restart")
		}
	}
	t.Logf("delivery resumed after %s", time.Since(start).Round(time.Second))
	if !received("gap", 35*time.Second) { // redelivered after the 30s ack wait if it was sent before we resubscribed
		t.Fatal("event published during the outage was not received")
	}
}
