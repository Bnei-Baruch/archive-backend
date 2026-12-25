package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"io/ioutil"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	log "github.com/Sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/Bnei-Baruch/archive-backend/integration"
	"github.com/Bnei-Baruch/archive-backend/mdb"
	"github.com/Bnei-Baruch/archive-backend/utils"
	"github.com/Bnei-Baruch/archive-backend/vectorindex"
)

var vectorIndexCmd = &cobra.Command{
	Use:   "vector-index",
	Short: "Index public transcripts, archive-stt lessons, blog posts and tweets into a Qdrant collection for semantic_search",
	Long: `Cuts public transcripts (doc/docx, or PDF where a unit has no doc/docx; paragraph windows), lessons marked
up by archive-stt (segments cut by meaning, with their annotations), blog posts and tweets into passages, embeds them with the ai-trns embedding service and writes them to a
Qdrant collection. Resumable: done documents are kept in --progress and skipped unless their markup changed.
Never writes to the collection the server searches ([vector].collection or the collection its alias points to).
See docs/vector-index.md.`,
	Run: vectorIndexFn,
}

var vi struct {
	collection, progress, dump, since, uidsFile                string
	languages, contentTypes, sttLanguages                      []string
	target, max, workers, batch, limit                         int
	maxReplay                                                  float64
	dryRun, dumpDocs, noTranscripts, noUntranscribed, noHeader bool
	noPDF, noBlogs, noTweets                                   bool
}

func init() {
	f := vectorIndexCmd.Flags()
	f.StringVar(&vi.collection, "collection", "", "Qdrant collection to write, e.g. archive_chunks_v2 (created if missing)")
	f.StringVar(&vi.progress, "progress", "vector-index-progress.tsv", "done documents, to resume")
	f.BoolVar(&vi.dryRun, "dry-run", false, "cut and count only: no embeddings, no writes")
	f.StringVar(&vi.dump, "dump", "", "with --dry-run: write the chunks as JSON lines to this file")
	f.BoolVar(&vi.dumpDocs, "dump-docs", false, "with --dry-run --dump: write the documents uncut instead (paragraphs, archive-stt segments at their largest), for chunking probes")
	f.StringVar(&vi.since, "since", "", "only units or files created since yyyy-mm-dd")
	f.StringVar(&vi.uidsFile, "uids", "", "only these content units (a file, one uid per line)")
	f.StringSliceVar(&vi.languages, "languages", nil, "only these languages")
	f.StringSliceVar(&vi.contentTypes, "content-types", nil, "only these content types (e.g. LESSON_PART)")
	f.StringSliceVar(&vi.sttLanguages, "stt-languages", []string{"he"}, "languages archive-stt marks up")
	f.IntVar(&vi.target, "target-words", vectorindex.DefaultTargetWords, "chunk size in words")
	f.IntVar(&vi.max, "max-words", vectorindex.DefaultMaxWords, "largest chunk in words")
	f.Float64Var(&vi.maxReplay, "max-replay-share", 0.8, "skip lesson segments playing an earlier lesson at least this share of their time (0: keep all)")
	f.IntVar(&vi.workers, "workers", 4, "documents in parallel")
	f.IntVar(&vi.batch, "embed-batch", 64, "inputs per embeddings call (the service takes at most 256)")
	f.IntVar(&vi.limit, "limit", 0, "at most this many transcripts (testing)")
	f.BoolVar(&vi.noTranscripts, "no-transcripts", false, "skip the MDB transcripts")
	f.BoolVar(&vi.noUntranscribed, "no-untranscribed", false, "skip archive-stt lessons without a transcript")
	f.BoolVar(&vi.noPDF, "no-pdf", false, "skip PDFs of units without a doc/docx in that language (needs archive-unzip's pdf2text)")
	f.BoolVar(&vi.noBlogs, "no-blogs", false, "skip blog posts")
	f.BoolVar(&vi.noTweets, "no-tweets", false, "skip tweets")
	f.BoolVar(&vi.noHeader, "no-header", false, "embed each chunk alone, without the unit and chapter titles above it (collections before 2026-12-25)")
	RootCmd.AddCommand(vectorIndexCmd)
}

func vectorIndexFn(cmd *cobra.Command, args []string) {
	log.SetFormatter(&log.TextFormatter{FullTimestamp: true})
	if vi.dumpDocs && (!vi.dryRun || vi.dump == "") {
		log.Fatal("--dump-docs needs --dry-run and --dump")
	}
	if vi.target < 50 || vi.max < vi.target {
		log.Fatal("--target-words must be at least 50 and --max-words at least --target-words")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	db, err := sql.Open("postgres", viper.GetString("mdb.url"))
	utils.Must(err)
	defer db.Close()
	utils.Must(db.PingContext(ctx))
	utils.Must(mdb.InitTypeRegistries(db))

	scope := vectorindex.Scope{Languages: vi.languages, ContentTypes: vi.contentTypes, Since: vi.since, Limit: vi.limit}
	if vi.uidsFile != "" {
		raw, err := ioutil.ReadFile(vi.uidsFile)
		utils.Must(err)
		for _, l := range strings.Split(string(raw), "\n") {
			if f := strings.Fields(l); len(f) > 0 && !strings.HasPrefix(f[0], "#") {
				scope.UnitUIDs = append(scope.UnitUIDs, f[0])
			}
		}
	}

	ix := &vectorindex.Indexer{
		Opt: vectorindex.Options{Collection: vi.collection, TargetWords: vi.target, MaxWords: vi.max,
			STTLanguages: vi.sttLanguages, MaxReplayShare: vi.maxReplay, Workers: vi.workers, EmbedBatch: vi.batch,
			DryRun: vi.dryRun, Dump: vi.dump, DumpDocs: vi.dumpDocs, NoHeader: vi.noHeader, Progress: vi.progress},
		Assets: integration.NewDefaultAssetsService(viper.GetString("assets_service.url"), 600*time.Second),
	}
	if u := viper.GetString("vector-index.archive-stt-url"); u != "" {
		ix.STT = vectorindex.NewSTT(u, 60*time.Second)
	}
	if !vi.dryRun {
		if vi.collection == "" {
			log.Fatal("--collection is required (e.g. archive_chunks_v2)")
		}
		ix.Embed = vectorindex.NewEmbedder(viperFirst("vector-index.embedding-url", "vector.embedding-url"),
			viperFirst("vector-index.embedding-api-key", "vector.embedding-api-key"),
			viperFirst("vector-index.embedding-model", "vector.embedding-model"), 5*time.Minute)
		ix.Qdrant = vectorindex.NewQdrant(viperFirst("vector-index.qdrant-url", "vector.qdrant-url"),
			viperFirst("vector-index.qdrant-api-key", "vector.qdrant-api-key"), 2*time.Minute)
		utils.Must(guardLiveCollection(ctx, ix.Qdrant, vi.collection))
		probe, _, err := ix.Embed.Embed(ctx, []string{"probe"})
		utils.Must(err)
		created, err := ix.Qdrant.EnsureCollection(ctx, vi.collection, len(probe[0]))
		utils.Must(err)
		log.Infof("vector-index: collection %s (created: %v), dim %d", vi.collection, created, len(probe[0]))
	}

	var docs []vectorindex.Doc
	if !vi.noTranscripts {
		ts, err := vectorindex.Transcripts(ctx, db, scope)
		utils.Must(err)
		log.Infof("vector-index: %d transcripts", len(ts))
		docs = append(docs, ts...)
	}
	if !vi.noPDF {
		ps, err := vectorindex.PDFs(ctx, db, scope)
		utils.Must(err)
		log.Infof("vector-index: %d PDFs of units without a doc/docx in their language", len(ps))
		if len(ps) > 0 { // fail now, not after hours, on an archive-unzip without pdf2text
			if _, err := ix.Assets.PDF2Text(ctx, ps[0].FileUID); err != nil {
				log.Fatalf("vector-index: pdf2text %s: %v (an archive-unzip without pdf2text? run with --no-pdf)", ps[0].FileUID, err)
			}
		}
		docs = append(docs, ps...)
	}
	if ix.STT != nil && !vi.noUntranscribed {
		for _, lang := range vi.sttLanguages {
			if len(vi.languages) > 0 && !containsString(vi.languages, lang) {
				continue
			}
			uids, err := ix.STT.Untranscribed(ctx, lang)
			utils.Must(err)
			if len(uids) > 0 { // fail now, not after hours, on an archive-stt without /segments
				_, err := ix.STT.Segments(ctx, uids[0], lang, vi.target, vi.max)
				utils.Must(err)
			}
			us, err := vectorindex.Units(ctx, db, uids, lang, scope)
			utils.Must(err)
			log.Infof("vector-index: %d archive-stt lessons without a transcript in %s (%d public)", len(uids), lang, len(us))
			docs = append(docs, us...)
		}
	}

	if !vi.noBlogs {
		bs, err := vectorindex.BlogPosts(ctx, db, scope)
		utils.Must(err)
		log.Infof("vector-index: %d blog posts", len(bs))
		docs = append(docs, bs...)
	}
	if !vi.noTweets {
		ts, err := vectorindex.Tweets(ctx, db, scope)
		utils.Must(err)
		log.Infof("vector-index: %d tweets", len(ts))
		docs = append(docs, ts...)
	}

	start := time.Now()
	err = ix.Run(ctx, docs)
	s := ix.Stats()
	log.Infof("vector-index: %d docs (%d by segments, %d by paragraphs), %d chunks, %d words (mean %.0f), "+
		"%d skipped as done, %d empty, %d failed, %d segments skipped as replays, %d chunks split; model %s; %s",
		s.Docs, s.BySegments, s.ByParagraphs, s.Chunks, s.Words, mean(s.Words, s.Chunks), s.Skipped, s.Empty, s.Failed,
		s.ReplaySkipped, s.Split, ix.Model(), time.Since(start).Round(time.Second))
	keys := make([]string, 0, len(s.WordsHist))
	for k := range s.WordsHist {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		log.Infof("vector-index: chunks of %s words: %d", k, s.WordsHist[k])
	}
	if err != nil {
		log.Fatalf("vector-index: stopped: %v", err)
	}
}

// guardLiveCollection refuses the collection the server searches, or the one its alias points to.
func guardLiveCollection(ctx context.Context, q *vectorindex.Qdrant, collection string) error {
	live := viper.GetString("vector.collection")
	if live == "" {
		return nil
	}
	if collection == live {
		return fmt.Errorf("--collection %s is the one the server searches ([vector].collection)", collection)
	}
	aliases, err := q.Aliases(ctx)
	if err != nil {
		return err
	}
	if _, isAlias := aliases[collection]; isAlias {
		return fmt.Errorf("--collection %s is an alias: give a collection name", collection)
	}
	if target, ok := aliases[live]; ok && target == collection {
		return fmt.Errorf("--collection %s is what %s points to: the server searches it", collection, live)
	}
	return nil
}

func viperFirst(keys ...string) string {
	for _, k := range keys {
		if v := viper.GetString(k); v != "" {
			return v
		}
	}
	return ""
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func mean(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}
