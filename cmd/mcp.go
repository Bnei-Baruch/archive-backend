package cmd

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	log "github.com/Sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/Bnei-Baruch/archive-backend/common"
	"github.com/Bnei-Baruch/archive-backend/integration"
	"github.com/Bnei-Baruch/archive-backend/mcp"
	"github.com/Bnei-Baruch/archive-backend/search"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
	llmtools "github.com/Bnei-Baruch/archive-backend/search/LLM/tools"
	"github.com/Bnei-Baruch/archive-backend/utils"
	"github.com/Bnei-Baruch/archive-backend/version"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Public read-only MCP server: archive search and lookup tools for external AI agents",
	Long: `Serves archive tools to AI clients (Claude, ChatGPT, Cursor and other MCP clients) over the Model Context
Protocol, Streamable HTTP transport. Runs no model and needs no AI credentials: only MDB (a read replica is
enough), Elasticsearch, and the assets service. Settings are in the [mcp] config section. See docs/mcp-server.md.`,
	Run: mcpFn,
}

func init() {
	mcpCmd.Flags().String("bind_address", "", "Bind address for the MCP server (default [mcp].bind-address).")
	viper.BindPFlag("mcp.bind-address", mcpCmd.Flags().Lookup("bind_address"))
	RootCmd.AddCommand(mcpCmd)
}

func mcpFn(cmd *cobra.Command, args []string) {
	viper.SetDefault("mcp.bind-address", ":8090")
	viper.SetDefault("mcp.path", "/mcp")
	viper.SetDefault("mcp.requests-per-minute", 120)
	viper.SetDefault("mcp.call-timeout", 60*time.Second)
	viper.SetDefault("mcp.semantic-search-per-minute", 20)
	viper.SetDefault("mcp.gather-per-minute", 10)
	viper.SetDefault("mcp.gather-concurrent", 4)
	viper.SetDefault("mcp.workshop-lineup-per-minute", 5)
	viper.SetDefault("mcp.workshop-lineup-concurrent", 2)
	viper.SetDefault("mcp.semantic-search-concurrent", 4)
	viper.SetDefault("mcp.archive-stt-url", "")
	viper.SetDefault("mcp.archive-stt-timeout", 5*time.Second)

	log.Infof("Starting archive MCP server version %s", version.Version)
	common.InitDataStores()
	defer common.Shutdown()

	semanticSearch, err := llm.SemanticSearchConfigFromConfig()
	utils.Must(err)

	tools, err := llmtools.NewPublicArchiveTools(llmtools.PublicArchiveToolsDeps{
		DB: common.DB,
		NewSearchEngine: func(resultTypes []string) (llmtools.ElasticsearchSearchEngine, error) {
			esc, err := common.ESC.GetClient()
			if err != nil {
				return nil, err
			}
			engine := search.NewESEngine(esc, common.DB, common.CACHE, common.TOKENS_CACHE, common.VARIABLES, resultTypes)
			engine.RespectCancellation = true
			return engine, nil
		},
		TimeoutForHighlight: viper.GetDuration("elasticsearch.timeout-for-highlight"),
		SiteURL:             viper.GetString("mcp.site-url"),
		SemanticSearch:      semanticSearch,
		Documents:           integration.NewDefaultAssetsService(viper.GetString("assets_service.url"), 60*time.Second),
		LessonMarkup:        lessonMarkup(),
	})
	utils.Must(err)

	server, err := mcp.NewServer(mcp.Options{
		Info: mcp.ServerInfo{
			Name:    "kabbalahmedia-archive",
			Title:   "Kabbalah Media archive",
			Version: version.Version,
		},
		Instructions:   mcp.DefaultInstructions,
		Prompts:        mcp.ArchivePrompts(),
		Tools:          tools,
		MaxResultBytes: viper.GetInt("mcp.max-result-bytes"),
		CallTimeout:    viper.GetDuration("mcp.call-timeout"),
		LogArguments:   viper.GetBool("mcp.log-arguments"),
		ToolLimits: map[string]mcp.ToolLimit{
			// Every call embeds the query on the shared GPU host.
			"semantic_search": {
				CallsPerMinute: viper.GetInt("mcp.semantic-search-per-minute"),
				Concurrent:     viper.GetInt("mcp.semantic-search-concurrent"),
			},
			// Up to seven Elasticsearch searches, a semantic search, and up to 60 candidate embeddings per call.
			"gather": {
				CallsPerMinute: viper.GetInt("mcp.gather-per-minute"),
				Concurrent:     viper.GetInt("mcp.gather-concurrent"),
			},
			// Up to three gather calls and two dozen transcripts per call.
			"workshop_lineup": {
				CallsPerMinute: viper.GetInt("mcp.workshop-lineup-per-minute"),
				Concurrent:     viper.GetInt("mcp.workshop-lineup-concurrent"),
			},
		},
	})
	utils.Must(err)

	handler, err := mcp.NewHTTPHandler(server, mcp.HTTPOptions{
		AllowedOrigins:    viper.GetStringSlice("mcp.allowed-origins"),
		MaxBodyBytes:      viper.GetInt64("mcp.max-body-bytes"),
		RequestsPerMinute: viper.GetInt("mcp.requests-per-minute"),
		TrustedProxies:    nilIfEmpty(viper.GetStringSlice("mcp.trusted-proxies")),
	})
	utils.Must(err)

	mux := http.NewServeMux()
	mux.Handle(viper.GetString("mcp.path"), handler)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	httpServer := &http.Server{
		Addr:              viper.GetString("mcp.bind-address"),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      viper.GetDuration("mcp.call-timeout") + 30*time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		log.Info("Stopping archive MCP server")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(ctx); err != nil {
			log.Errorf("MCP server shutdown: %v", err)
		}
	}()

	log.Infof("Archive MCP server listening on %s%s (%d tools)", httpServer.Addr, viper.GetString("mcp.path"), len(tools))
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("MCP server: %v", err)
	}
}

// lessonMarkup is the archive-stt client, nil when mcp.archive-stt-url is empty.
func lessonMarkup() llmtools.ArchiveLessonMarkup {
	base := strings.TrimSpace(viper.GetString("mcp.archive-stt-url"))
	if base == "" {
		return nil
	}
	return integration.NewArchiveSTT(base, viper.GetDuration("mcp.archive-stt-timeout"))
}

func nilIfEmpty(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return values
}
