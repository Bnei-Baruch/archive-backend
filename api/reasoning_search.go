package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	log "github.com/Sirupsen/logrus"
	"github.com/spf13/viper"
	"golang.org/x/text/language/display"
	"gopkg.in/gin-gonic/gin.v1"

	"github.com/Bnei-Baruch/archive-backend/consts"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
	"github.com/Bnei-Baruch/archive-backend/utils"
)

type ReasoningSearchRequest struct {
	SessionID       *string `json:"session_id" form:"session_id"`
	CancelSessionID *string `json:"cancel_session_id" form:"cancel_session_id"`
	Query           string  `json:"q" form:"q"`
	Deb             bool    `json:"deb" form:"deb" binding:"omitempty"` // TODO: deb should later be allowed only for developers/admins (Keycloak role)
	UILanguage      string  `json:"ui_language" form:"ui_language" binding:"omitempty,len=2"`
	IsRapid         bool    `json:"is_rapid" form:"is_rapid" binding:"omitempty"`
}

type ReasoningSearchCancelRequest struct {
	SessionID string `json:"session_id" form:"session_id"`
}

const (
	reasoningSearchDisplayHighlightMaxItems     = 3
	reasoningSearchDisplayHighlightMaxRunes     = 450
	reasoningSearchRapidClassificationBatchSize = 20
	reasoningSearchRapidClassificationAttempts  = 2
	reasoningSearchRapidGoodResultsThreshold    = 6
	reasoningSearchRapidSearchSize              = 12
	defaultReasoningSearchMaxQueryCharacters    = 1600
	reasoningSearchQueryTooLongErrorCode        = "reasoning_search_query_too_long"
)

type reasoningSearchQueryTooLongError struct {
	MaxCharacters    int
	ActualCharacters int
}

func (e *reasoningSearchQueryTooLongError) Error() string {
	return fmt.Sprintf("q must not exceed %d characters", e.MaxCharacters)
}

type rapidGatherResponse struct {
	llm.ReasoningSearchResponse `json:"-"`
	Done                        bool `json:"done"`
	NoResults                   bool `json:"no_results"`
}

type rapidClassificationResponse struct {
	Results []llm.ReasoningSearchRapidClassification `json:"results"`
}

type rapidFinalizerResponse struct {
	Summary     string   `json:"summary"`
	OrderedUIDs []string `json:"ordered_uids"`
}

type reasoningSearchStatusResponse struct {
	*llm.ReasoningProgressStatus
	RapidResultsAvailable bool                        `json:"rapid_results_available,omitempty"`
	RapidResults          []llm.ReasoningSearchResult `json:"rapid_results,omitempty"`
}

var (
	errReasoningSearchAlreadyRunning  = errors.New("reasoning search is already running for this session")
	errReasoningSearchResultsNotReady = errors.New("reasoning search results are not ready yet")
	errReasoningSearchFailed          = errors.New("reasoning search failed")
	errReasoningSearchCanceled        = errors.New("reasoning search was canceled")
	errReasoningSearchQueryMismatch   = errors.New("reasoning search query mismatch")
)

const reasoningSearchDraftMinInterval = 15 * time.Second
const reasoningSearchDraftMinResults = 8
const reasoningSearchDraftInstruction = `Draft mode: prepare a partial archive search response from Elasticsearch results that were already collected while the main reasoning search is still running.
Use only the supplied Elasticsearch results. Do not invent results or IDs.
Use search_highlights as Elasticsearch evidence for the result itself.
Some results may include lookup_evidence from AI source/transcript lookup tools. Use this evidence only to judge and explain relevance of the supplied Elasticsearch result; do not treat evidence as a separate result.
Keep mdb_uid values exactly as provided.
The summary must say that the user asked for fast results and the answer is based on results gathered so far.`

const reasoningSearchRapidGatherInstruction = `Rapid search gather mode: use archive tools to collect strong Elasticsearch candidates for the user query.
Do not create final search results for the user. Return only the JSON object required by the schema.
Use size=%d for Elasticsearch searches. Use from to request another page only when needed.
Search in the UI/query language first. Wait for those search results before deciding whether another language is needed; do not issue cross-language searches in the initial tool batch.
Search another language only when relevant evidence is still missing.
Prefer Elasticsearch searches that collect varied candidate types. Use AI source/transcript tools only when they can add useful evidence to candidates already found.
If you conclude that the archive has no relevant results for the query, return no_results=true.
Set no_results=false in every other case, including uncertainty or incomplete investigation.`

const reasoningSearchRapidFinalizerInstruction = `Rapid search finalizer mode: re-rank already-classified rapid search results and write the final summary.
Use only supplied candidates. Do not invent results or IDs.
Return ordered_uids with the supplied mdb_uid values in the best display order. Return every supplied mdb_uid exactly once.
Use search_highlights and lookup_evidence only to decide ranking and summary; do not treat evidence as a separate result.
If previous_response is provided, use it only to understand the follow-up query and conversation context.
Keep mdb_uid values exactly as provided.`

// Async flow entrypoint: start work in background and return a workflow
// session_id immediately. The client then polls status and later fetches the
// stored response snapshot for that session.
func ReasoningSearchStartHandler(c *gin.Context) {
	r := ReasoningSearchRequest{}
	if c.Bind(&r) != nil {
		return
	}
	if err := normalizeReasoningSearchRequest(&r); err != nil {
		abortReasoningSearchValidationError(c, err)
		return
	}
	if !allowReasoningSearchMode(c, r.IsRapid) {
		return
	}

	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.Tools == nil || runtime.Progress == nil || runtime.Workflow == nil || runtime.Cancellations == nil {
		NewInternalError(errors.New("reasoning workflow is not initialized")).Abort(c)
		return
	}
	db := c.MustGet("MDB_DB").(*sql.DB)

	run := admitReasoningSearchRun(c, runtime, context.Background())
	if run == nil {
		return
	}
	launched := false
	defer func() {
		if !launched {
			run.Finish()
		}
	}()
	if r.CancelSessionID != nil {
		cancelReasoningSearchSession(runtime, *r.CancelSessionID)
	}

	sessionID, err := prepareReasoningSearchSession(run.Context, runtime, &r)
	if err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		var maxFollowupsErr *llm.MaxReasoningFollowupsError
		if errors.As(err, &maxFollowupsErr) {
			NewHttpError(http.StatusUnprocessableEntity, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		if errors.Is(err, errReasoningSearchAlreadyRunning) {
			NewHttpError(http.StatusConflict, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}

	run.Commit()
	requestCopy := r
	// Async work is intentionally detached from the request context; that context
	// is canceled when this handler returns after sending 202 Accepted.
	cancellationToken := runtime.Cancellations.Set(sessionID, run.Cancel)
	go func() {
		defer run.Finish()
		executeReasoningSearchInBackground(run.Context, runtime, db, requestCopy, sessionID, cancellationToken)
	}()
	launched = true

	c.JSON(http.StatusAccepted, gin.H{
		"session_id":   sessionID,
		"result_ready": false,
	})
}

func ReasoningSearchCancelHandler(c *gin.Context) {
	sessionID := strings.TrimSpace(c.Query("session_id"))
	if sessionID == "" {
		r := ReasoningSearchCancelRequest{}
		if c.Bind(&r) != nil {
			return
		}
		sessionID = strings.TrimSpace(r.SessionID)
	}
	if sessionID == "" {
		NewBadRequestError(errors.New("session_id is required")).Abort(c)
		return
	}

	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.Progress == nil || runtime.Cancellations == nil {
		NewInternalError(errors.New("reasoning workflow is not initialized")).Abort(c)
		return
	}

	canceled := cancelReasoningSearchSession(runtime, sessionID)
	c.JSON(http.StatusOK, gin.H{
		"session_id": sessionID,
		"canceled":   canceled,
	})
}

func ReasoningSearchFinishNowHandler(c *gin.Context) {
	if !allowReasoningSearchMode(c, false) {
		return
	}
	sessionID := strings.TrimSpace(c.Query("session_id"))
	if sessionID == "" {
		r := ReasoningSearchCancelRequest{}
		if c.Bind(&r) != nil {
			return
		}
		sessionID = strings.TrimSpace(r.SessionID)
	}
	if sessionID == "" {
		NewBadRequestError(errors.New("session_id is required")).Abort(c)
		return
	}

	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.Progress == nil || runtime.Workflow == nil {
		NewInternalError(errors.New("reasoning workflow is not initialized")).Abort(c)
		return
	}
	if err := refreshReasoningSearchSession(runtime, sessionID); err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}
	if workflowSession, err := runtime.Workflow.Get(sessionID); err == nil && workflowSession.Rapid {
		NewBadRequestError(errors.New("finish-now is not supported for rapid reasoning search")).Abort(c)
		return
	}
	progressStatus, _ := runtime.Progress.Get(sessionID)
	if err := runtime.Workflow.RequestFinishNow(sessionID); err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}

	response, err := runtime.Workflow.FinalizeWithDraft(sessionID)
	if err != nil {
		// Roll back the intent flag when no draft could actually be returned.
		if clearErr := runtime.Workflow.ClearFinishNowRequest(sessionID); clearErr != nil && !errors.Is(clearErr, llm.ErrReasoningSessionNotFoundOrExpired) {
			log.Warnf("Reasoning Search failed clearing finish-now request session=%s: %v", sessionID, clearErr)
		}
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		if errors.Is(err, llm.ErrReasoningDraftNotReady) {
			NewHttpError(http.StatusConflict, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}
	log.Infof("Reasoning Search finish-now returned stored draft session=%s results=%d", sessionID, len(response.Results))
	if runtime.Cancellations != nil {
		canceled := runtime.Cancellations.Cancel(sessionID)
		log.Infof("Reasoning Search finish-now canceled active background run session=%s canceled=%t", sessionID, canceled)
	}
	if progressStatus != nil {
		runtime.Progress.CompleteRun(sessionID, progressStatus.RunRevision, 0)
	} else {
		runtime.Progress.Complete(sessionID, 0)
	}

	c.JSON(http.StatusOK, gin.H{
		"session_id":   sessionID,
		"draft_used":   true,
		"result_ready": true,
	})
}

// ReasoningCache is shared by query and is not tied to a workflow session.
// On a hit, create a fresh session snapshot so clients can keep using the
// normal status/result/follow-up flow with a session_id.
func ReasoningSearchCacheHandler(c *gin.Context) {
	r := ReasoningSearchRequest{}
	if c.Bind(&r) != nil {
		return
	}
	if err := normalizeReasoningSearchRequest(&r); err != nil {
		abortReasoningSearchValidationError(c, err)
		return
	}
	if !allowReasoningSearchMode(c, r.IsRapid) {
		return
	}
	r.SessionID = nil
	r.CancelSessionID = nil

	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.ReasoningCache == nil || runtime.Progress == nil || runtime.Workflow == nil {
		NewInternalError(errors.New("reasoning workflow is not initialized")).Abort(c)
		return
	}

	cacheKey, cacheEligible := llm.ReasoningSearchCacheKeyForQuery(r.Query, r.IsRapid, reasoningSearchOutputLanguageName(r.UILanguage, r.Query))
	if !cacheEligible {
		c.JSON(http.StatusOK, gin.H{"cache_hit": false})
		return
	}
	cachedEntry, ok := runtime.ReasoningCache.Get(cacheKey)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"cache_hit": false})
		return
	}

	run := admitReasoningSearchRun(c, runtime, c.Request.Context())
	if run == nil {
		return
	}
	defer run.Finish()
	sessionID, err := prepareReasoningSearchSession(run.Context, runtime, &r)
	if err != nil {
		NewInternalError(err).Abort(c)
		return
	}
	run.Commit()
	db := c.MustGet("MDB_DB").(*sql.DB)
	workflowSession, err := runtime.Workflow.Get(sessionID)
	if err != nil {
		NewInternalError(err).Abort(c)
		return
	}
	reasoningStage := workflowSession.Stages[llm.ReasoningWorkflowStageReasoning]
	started := time.Now()
	if err := storeReasoningSearchCachedResponse(runtime, db, r, sessionID, cachedEntry, reasoningStage.MaxFollowups); err != nil {
		NewInternalError(err).Abort(c)
		return
	}
	logReasoningSearchRun(runtime, r, sessionID, "cache", started, nil)

	c.JSON(http.StatusOK, gin.H{
		"cache_hit":  true,
		"session_id": sessionID,
	})
}

func ReasoningSearchStatusHandler(c *gin.Context) {
	sessionID := strings.TrimSpace(c.Query("session_id"))
	if sessionID == "" {
		NewBadRequestError(errors.New("session_id is required")).Abort(c)
		return
	}

	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.Progress == nil || runtime.Workflow == nil {
		NewInternalError(errors.New("LLM_REASONING_PROGRESS is not initialized")).Abort(c)
		return
	}

	if err := refreshReasoningSearchSession(runtime, sessionID); err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}

	status, err := runtime.Progress.Get(sessionID)
	if err != nil {
		if errors.Is(err, llm.ErrReasoningProgressNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}

	response := reasoningSearchStatusResponse{ReasoningProgressStatus: status}
	workflowSession, sessionErr := runtime.Workflow.Get(sessionID)
	if sessionErr == nil && workflowSession.Rapid {
		db, _ := c.MustGet("MDB_DB").(*sql.DB)
		if results, err := buildRapidVisibleResults(db, workflowSession.UILanguage, workflowSession); err == nil && len(results) > 0 {
			response.RapidResultsAvailable = true
			response.RapidResults = results
		}
	}

	c.JSON(http.StatusOK, response)
}

// Opt-in synchronous entrypoint for manual testing. Production clients use
// /search/reasoning/start + status + result.
func ReasoningSearchHandler(c *gin.Context) {
	if !viper.GetBool("llm.sync-endpoint-enabled") {
		NewHttpError(http.StatusForbidden, errors.New("synchronous reasoning search requires llm.sync-endpoint-enabled=true"), gin.ErrorTypePublic).Abort(c)
		return
	}
	r := ReasoningSearchRequest{}
	if c.Bind(&r) != nil {
		return
	}
	if err := normalizeReasoningSearchRequest(&r); err != nil {
		abortReasoningSearchValidationError(c, err)
		return
	}
	if !allowReasoningSearchMode(c, r.IsRapid) {
		return
	}

	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.Progress == nil || runtime.Workflow == nil {
		NewInternalError(errors.New("reasoning workflow is not initialized")).Abort(c)
		return
	}
	db := c.MustGet("MDB_DB").(*sql.DB)
	run := admitReasoningSearchRun(c, runtime, c.Request.Context())
	if run == nil {
		return
	}
	defer run.Finish()
	sessionID, err := prepareReasoningSearchSession(run.Context, runtime, &r)
	if err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		var maxFollowupsErr *llm.MaxReasoningFollowupsError
		if errors.As(err, &maxFollowupsErr) {
			NewHttpError(http.StatusUnprocessableEntity, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		if errors.Is(err, errReasoningSearchAlreadyRunning) {
			NewHttpError(http.StatusConflict, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}
	run.Commit()
	if err := executeReasoningSearchForSessionByMode(run.Context, runtime, db, r, sessionID, false); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			log.Warnf("Reasoning Search synchronous execution timed out session=%s: %v", sessionID, err)
		}
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		if isReasoningSearchCancellation(err) {
			NewHttpError(499, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		var maxIterationsErr *llm.MaxReasoningIterationsError
		if errors.As(err, &maxIterationsErr) {
			NewHttpError(http.StatusUnprocessableEntity, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}

	workflowSession, err := runtime.Workflow.Get(sessionID)
	if err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}
	if len(workflowSession.ResponseSnapshotJSON) != 0 {
		c.Data(http.StatusOK, "application/json; charset=utf-8", workflowSession.ResponseSnapshotJSON)
		return
	}

	status, err := runtime.Progress.Get(sessionID)
	if err != nil {
		if errors.Is(err, llm.ErrReasoningProgressNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}
	switch status.State {
	case llm.ReasoningProgressStateCanceled:
		NewHttpError(http.StatusUnprocessableEntity, errReasoningSearchCanceled, gin.ErrorTypePublic).Abort(c)
		return
	case llm.ReasoningProgressStateFailed:
		NewHttpError(http.StatusUnprocessableEntity, errReasoningSearchFailed, gin.ErrorTypePublic).Abort(c)
		return
	case llm.ReasoningProgressStateCompleted:
		NewInternalError(errors.New("reasoning search completed without stored response snapshot")).Abort(c)
		return
	default:
		NewHttpError(http.StatusConflict, errReasoningSearchResultsNotReady, gin.ErrorTypePublic).Abort(c)
		return
	}
}

// Async flow result endpoint: fetch the stored response snapshot for a
// background reasoning run by workflow session_id.
func ReasoningSearchResultHandler(c *gin.Context) {
	sessionID := strings.TrimSpace(c.Query("session_id"))
	if sessionID == "" {
		NewBadRequestError(errors.New("session_id is required")).Abort(c)
		return
	}

	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.Progress == nil || runtime.Workflow == nil {
		NewInternalError(errors.New("reasoning workflow is not initialized")).Abort(c)
		return
	}

	if err := refreshReasoningSearchSession(runtime, sessionID); err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}

	workflowSession, err := runtime.Workflow.Get(sessionID)
	if err != nil {
		if errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}
	if len(workflowSession.ResponseSnapshotJSON) != 0 {
		c.Data(http.StatusOK, "application/json; charset=utf-8", workflowSession.ResponseSnapshotJSON)
		return
	}

	status, err := runtime.Progress.Get(sessionID)
	if err != nil {
		if errors.Is(err, llm.ErrReasoningProgressNotFoundOrExpired) {
			NewHttpError(http.StatusNotFound, err, gin.ErrorTypePublic).Abort(c)
			return
		}
		NewInternalError(err).Abort(c)
		return
	}
	switch status.State {
	case llm.ReasoningProgressStateCanceled:
		NewHttpError(http.StatusUnprocessableEntity, errReasoningSearchCanceled, gin.ErrorTypePublic).Abort(c)
		return
	case llm.ReasoningProgressStateFailed:
		NewHttpError(http.StatusUnprocessableEntity, errReasoningSearchFailed, gin.ErrorTypePublic).Abort(c)
		return
	case llm.ReasoningProgressStateCompleted:
		NewInternalError(errors.New("reasoning search completed without stored response snapshot")).Abort(c)
		return
	default:
		NewHttpError(http.StatusConflict, errReasoningSearchResultsNotReady, gin.ErrorTypePublic).Abort(c)
		return
	}
}

func normalizeReasoningSearchRequest(r *ReasoningSearchRequest) error {
	r.Query = strings.TrimSpace(r.Query)
	if r.Query == "" {
		return errors.New("q is required")
	}
	maxQueryCharacters := viper.GetInt("llm.reasoning-search-max-query-characters")
	if maxQueryCharacters <= 0 {
		maxQueryCharacters = defaultReasoningSearchMaxQueryCharacters
	}
	actualQueryCharacters := utf8.RuneCountInString(r.Query)
	if actualQueryCharacters > maxQueryCharacters {
		return &reasoningSearchQueryTooLongError{
			MaxCharacters:    maxQueryCharacters,
			ActualCharacters: actualQueryCharacters,
		}
	}
	r.Query = rewriteReasoningSearchQuery(r.Query)
	r.UILanguage = strings.ToLower(strings.TrimSpace(r.UILanguage))
	if r.SessionID != nil {
		trimmedSessionID := strings.TrimSpace(*r.SessionID)
		if trimmedSessionID == "" {
			return errors.New("session_id cannot be empty")
		}
		r.SessionID = &trimmedSessionID
	}
	if r.CancelSessionID != nil {
		trimmedSessionID := strings.TrimSpace(*r.CancelSessionID)
		if trimmedSessionID == "" {
			r.CancelSessionID = nil
		} else {
			r.CancelSessionID = &trimmedSessionID
		}
	}
	return nil
}

func abortReasoningSearchValidationError(c *gin.Context, err error) {
	queryTooLongErr := &reasoningSearchQueryTooLongError{}
	if errors.As(err, &queryTooLongErr) {
		c.Abort()
		c.JSON(http.StatusBadRequest, gin.H{
			"status":            "error",
			"code":              reasoningSearchQueryTooLongErrorCode,
			"error":             queryTooLongErr.Error(),
			"field":             "q",
			"max_characters":    queryTooLongErr.MaxCharacters,
			"actual_characters": queryTooLongErr.ActualCharacters,
		})
		return
	}
	NewBadRequestError(err).Abort(c)
}

// Both flows share the same preparation rules so follow-up limits, progress
// reset, and previous response snapshot cleanup stay consistent.
func prepareReasoningSearchSession(ctx context.Context, runtime *llm.Runtime, r *ReasoningSearchRequest) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if runtime == nil || runtime.Progress == nil || runtime.Workflow == nil {
		return "", errors.New("reasoning workflow is not initialized")
	}

	workflowStore := runtime.Workflow
	progressStore := runtime.Progress

	if r.SessionID != nil {
		sessionID := *r.SessionID
		workflowSession, err := workflowStore.Get(sessionID)
		if err != nil {
			return "", err
		}
		effectiveUILanguage := r.UILanguage
		if effectiveUILanguage == "" {
			effectiveUILanguage = workflowSession.UILanguage
		}
		reasoningStage, ok := workflowSession.Stages[llm.ReasoningWorkflowStageReasoning]
		if !ok || strings.TrimSpace(reasoningStage.ProviderSessionID) == "" {
			return "", llm.ErrReasoningSessionNotFoundOrExpired
		}
		if !workflowSession.FinalizedFromDraft && !workflowSession.Rapid {
			refreshProviderReasoningSession(runtime, reasoningStage)
		}
		if status, err := progressStore.Get(sessionID); err == nil {
			if !status.Done && len(workflowSession.ResponseSnapshotJSON) == 0 {
				if len(workflowSession.DraftResponseJSON) == 0 {
					return "", errReasoningSearchAlreadyRunning
				}
				// A ready draft alone is not enough: only allow fast follow-up after
				// an explicit finish-now request from the client.
				if !workflowSession.FinishNowRequested {
					return "", errReasoningSearchAlreadyRunning
				}
				// The user already asked to stop early; promote the ready draft to the
				// official response so the follow-up can continue from visible results.
				if _, err := workflowStore.FinalizeWithDraft(sessionID); err != nil {
					return "", err
				}
				progressStore.Complete(sessionID, status.Iteration)
				workflowSession, err = workflowStore.Get(sessionID)
				if err != nil {
					return "", err
				}
				reasoningStage = workflowSession.Stages[llm.ReasoningWorkflowStageReasoning]
			}
		} else if !errors.Is(err, llm.ErrReasoningProgressNotFoundOrExpired) {
			return "", err
		}
		isFollowup := workflowSession.InitialRequestCompleted || workflowSession.FinalizedFromDraft
		if isFollowup {
			if workflowSession.FollowupCount >= reasoningStage.MaxFollowups {
				return "", &llm.MaxReasoningFollowupsError{MaxFollowups: reasoningStage.MaxFollowups}
			}
			nextFollowupCount := workflowSession.FollowupCount + 1
			modeChanged := workflowSession.Rapid != r.IsRapid
			if modeChanged && len(workflowSession.ResponseSnapshotJSON) == 0 {
				return "", errReasoningSearchAlreadyRunning
			}
			if r.IsRapid {
				rapidConfig := runtime.RapidConfig
				if rapidConfig == nil {
					return "", errors.New("rapid reasoning search is not initialized")
				}
				service := runtime.Services[rapidConfig.Gather.Provider]
				if service == nil {
					return "", errors.New("rapid gather llm service is not initialized")
				}
				providerSessionID, err := service.ReserveReasoningSession(ctx, rapidConfig.Gather.Model, &rapidConfig.Gather.Effort)
				if err != nil {
					return "", err
				}
				gatherStage := llm.ReasoningWorkflowStageSession{
					Provider:          rapidConfig.Gather.Provider,
					Model:             rapidConfig.Gather.Model,
					ReasoningEffort:   rapidConfig.Gather.Effort,
					MaxTokens:         rapidConfig.Gather.MaxTokens,
					MaxIterations:     rapidConfig.Gather.MaxIterations,
					MaxFollowups:      reasoningStage.MaxFollowups,
					ProviderSessionID: providerSessionID,
				}
				if err := workflowStore.StartRapidFollowupFromSnapshot(sessionID, r.Query, effectiveUILanguage, nextFollowupCount, gatherStage); err != nil {
					if errors.Is(err, llm.ErrReasoningDraftNotReady) {
						return "", errReasoningSearchAlreadyRunning
					}
					return "", err
				}
				if err := workflowStore.SetStage(sessionID, llm.ReasoningWorkflowStageRapidClassifier, llm.ReasoningWorkflowStageSession{
					Provider:        rapidConfig.Classifier.Provider,
					Model:           rapidConfig.Classifier.Model,
					ReasoningEffort: rapidConfig.Classifier.Effort,
					MaxTokens:       rapidConfig.Classifier.MaxTokens,
				}); err != nil {
					return "", err
				}
				if rapidConfig.FinalizerEnabled {
					if err := workflowStore.SetStage(sessionID, llm.ReasoningWorkflowStageRapidFinalizer, llm.ReasoningWorkflowStageSession{
						Provider:        rapidConfig.Finalizer.Provider,
						Model:           rapidConfig.Finalizer.Model,
						ReasoningEffort: rapidConfig.Finalizer.Effort,
						MaxTokens:       rapidConfig.Finalizer.MaxTokens,
					}); err != nil {
						return "", err
					}
				}
				progressStore.Reserve(sessionID, r.Deb)
				progressStore.SetIterationOffset(sessionID, 0)
				return sessionID, nil
			}
			if modeChanged {
				reasoningConfig, err := llm.ReasoningSearchConfigFromConfig()
				if err != nil {
					return "", err
				}
				service := runtime.Services[reasoningConfig.Provider]
				if service == nil {
					return "", errors.New("reasoning llm service is not initialized")
				}
				providerSessionID, err := service.ReserveReasoningSession(ctx, reasoningConfig.Model, &reasoningConfig.Effort)
				if err != nil {
					return "", err
				}
				reasoningStage = llm.ReasoningWorkflowStageSession{
					Provider:           reasoningConfig.Provider,
					Model:              reasoningConfig.Model,
					ReasoningEffort:    reasoningConfig.Effort,
					MaxTokens:          reasoningConfig.MaxTokens,
					MaxIterations:      reasoningConfig.MaxIterations,
					RerunMaxIterations: reasoningConfig.RerunMaxIterations,
					MaxFollowups:       reasoningStage.MaxFollowups,
					ProviderSessionID:  providerSessionID,
				}
				// Rapid -> non-rapid follow-up cannot use the rapid provider
				// history. Start a fresh non-rapid reasoning session from the
				// visible response snapshot the user already received.
				if err := workflowStore.StartNonRapidFollowupFromSnapshot(sessionID, r.Query, effectiveUILanguage, nextFollowupCount, reasoningStage); err != nil {
					if errors.Is(err, llm.ErrReasoningDraftNotReady) {
						return "", errReasoningSearchAlreadyRunning
					}
					return "", err
				}
				if reasoningConfig.Verification != nil {
					if err := workflowStore.SetStage(sessionID, llm.ReasoningWorkflowStageVerification, llm.ReasoningWorkflowStageSession{
						Provider:                      reasoningConfig.Verification.Provider,
						Model:                         reasoningConfig.Verification.Model,
						ReasoningEffort:               reasoningConfig.Verification.Effort,
						MaxTokens:                     reasoningConfig.Verification.MaxTokens,
						MaxInputTokensForVerification: reasoningConfig.Verification.MaxInputTokens,
					}); err != nil {
						return "", err
					}
				}
				progressStore.Reserve(sessionID, r.Deb)
				progressStore.SetIterationOffset(sessionID, 0)
				return sessionID, nil
			}
			if workflowSession.FinalizedFromDraft {
				service := runtime.Services[reasoningStage.Provider]
				if service == nil {
					return "", errors.New("reasoning llm service is not initialized")
				}
				providerSessionID, err := service.ReserveReasoningSession(ctx, reasoningStage.Model, &reasoningStage.ReasoningEffort)
				if err != nil {
					return "", err
				}
				reasoningStage.ProviderSessionID = providerSessionID
				if err := workflowStore.StartDraftFollowup(sessionID, r.Query, nextFollowupCount, reasoningStage); err != nil {
					return "", err
				}
				progressStore.Reserve(sessionID, r.Deb)
				progressStore.SetIterationOffset(sessionID, 0)
				return sessionID, nil
			}
			// Non-rapid -> non-rapid follow-up should keep the provider-native
			// continuation state (OpenAI previous_response_id, replay history,
			// etc.). Only mode switches and draft follow-ups seed from snapshots.
			if err := workflowStore.StartNonRapidFollowup(sessionID, r.Query, effectiveUILanguage, nextFollowupCount); err != nil {
				if errors.Is(err, llm.ErrReasoningDraftNotReady) {
					return "", errReasoningSearchAlreadyRunning
				}
				return "", err
			}
			progressStore.Reserve(sessionID, r.Deb)
			progressStore.SetIterationOffset(sessionID, 0)
			return sessionID, nil
		}
		if err := workflowStore.SetResponseSnapshot(sessionID, nil); err != nil {
			return "", err
		}
		if err := workflowStore.SetQuery(sessionID, r.Query, effectiveUILanguage); err != nil {
			return "", err
		}
		progressStore.Reserve(sessionID, r.Deb)
		progressStore.SetIterationOffset(sessionID, 0)
		return sessionID, nil
	}

	var reasoningConfig *llm.ReasoningSearchConfig
	var err error
	if r.IsRapid {
		if runtime.RapidConfig == nil {
			return "", errors.New("rapid reasoning search is not initialized")
		}
		maxFollowups, err := llm.ReasoningSearchMaxFollowupsFromConfig()
		if err != nil {
			return "", err
		}
		gather := runtime.RapidConfig.Gather
		reasoningConfig = &llm.ReasoningSearchConfig{
			Provider: gather.Provider, Model: gather.Model, Effort: gather.Effort,
			MaxTokens: gather.MaxTokens, MaxIterations: gather.MaxIterations, MaxFollowups: maxFollowups,
		}
	} else {
		reasoningConfig, err = llm.ReasoningSearchConfigFromConfig()
		if err != nil {
			return "", err
		}
	}
	service := runtime.Services[reasoningConfig.Provider]
	if service == nil {
		return "", errors.New("reasoning llm service is not initialized")
	}

	providerSessionID, err := service.ReserveReasoningSession(ctx, reasoningConfig.Model, &reasoningConfig.Effort)
	if err != nil {
		return "", err
	}

	sessionID, err := workflowStore.Create(llm.ReasoningWorkflowStageReasoning, llm.ReasoningWorkflowStageSession{
		Provider:           reasoningConfig.Provider,
		Model:              reasoningConfig.Model,
		ReasoningEffort:    reasoningConfig.Effort,
		MaxTokens:          reasoningConfig.MaxTokens,
		MaxIterations:      reasoningConfig.MaxIterations,
		RerunMaxIterations: reasoningConfig.RerunMaxIterations,
		MaxFollowups:       reasoningConfig.MaxFollowups,
		ProviderSessionID:  providerSessionID,
	})
	if err != nil {
		return "", err
	}
	if err := workflowStore.SetQuery(sessionID, r.Query, r.UILanguage); err != nil {
		return "", err
	}
	if r.IsRapid {
		if err := workflowStore.SetRapid(sessionID, true); err != nil {
			return "", err
		}
		if err := workflowStore.SetStage(sessionID, llm.ReasoningWorkflowStageRapidClassifier, llm.ReasoningWorkflowStageSession{
			Provider:        runtime.RapidConfig.Classifier.Provider,
			Model:           runtime.RapidConfig.Classifier.Model,
			ReasoningEffort: runtime.RapidConfig.Classifier.Effort,
			MaxTokens:       runtime.RapidConfig.Classifier.MaxTokens,
		}); err != nil {
			return "", err
		}
		if runtime.RapidConfig.FinalizerEnabled {
			if err := workflowStore.SetStage(sessionID, llm.ReasoningWorkflowStageRapidFinalizer, llm.ReasoningWorkflowStageSession{
				Provider:        runtime.RapidConfig.Finalizer.Provider,
				Model:           runtime.RapidConfig.Finalizer.Model,
				ReasoningEffort: runtime.RapidConfig.Finalizer.Effort,
				MaxTokens:       runtime.RapidConfig.Finalizer.MaxTokens,
			}); err != nil {
				return "", err
			}
		}
	}
	if reasoningConfig.Verification != nil {
		if err := workflowStore.SetStage(sessionID, llm.ReasoningWorkflowStageVerification, llm.ReasoningWorkflowStageSession{
			Provider:                      reasoningConfig.Verification.Provider,
			Model:                         reasoningConfig.Verification.Model,
			ReasoningEffort:               reasoningConfig.Verification.Effort,
			MaxTokens:                     reasoningConfig.Verification.MaxTokens,
			MaxInputTokensForVerification: reasoningConfig.Verification.MaxInputTokens,
		}); err != nil {
			return "", err
		}
	}
	if reasoningConfig.Planning != nil {
		if err := workflowStore.SetStage(sessionID, llm.ReasoningWorkflowStagePlanning, llm.ReasoningWorkflowStageSession{
			Provider:        reasoningConfig.Planning.Provider,
			Model:           reasoningConfig.Planning.Model,
			ReasoningEffort: reasoningConfig.Planning.Effort,
			MaxTokens:       reasoningConfig.Planning.MaxTokens,
		}); err != nil {
			return "", err
		}
	}
	if err := workflowStore.SetResponseSnapshot(sessionID, nil); err != nil {
		return "", err
	}
	progressStore.Reserve(sessionID, r.Deb)
	progressStore.SetIterationOffset(sessionID, 0)
	return sessionID, nil
}

func storeReasoningSearchCachedResponse(runtime *llm.Runtime, db *sql.DB, r ReasoningSearchRequest, sessionID string, cachedEntry *llm.ReasoningSearchCacheEntry, maxFollowups int) error {
	if runtime == nil || runtime.Workflow == nil || runtime.Progress == nil {
		return errors.New("reasoning workflow is not initialized")
	}
	if cachedEntry == nil {
		return errors.New("reasoning search cache entry is nil")
	}
	progressStatus, err := runtime.Progress.Get(sessionID)
	if err != nil {
		return err
	}

	cachedEntry.Query = r.Query
	if err := runtime.Workflow.SetFollowupState(sessionID, true, 0); err != nil {
		return err
	}

	response := llm.ReasoningSearchResponse{
		Query:     r.Query,
		Summary:   cachedEntry.Summary,
		NoResults: cachedEntry.NoResults,
		CacheHit:  true,
		Results:   append([]llm.ReasoningSearchResult(nil), cachedEntry.Results...),
	}
	response.SetUsedTools([]string{})
	response.SetSessionID(sessionID)
	response.Results, err = enrichReasoningSearchResults(db, r.UILanguage, response.Results)
	if err != nil {
		return err
	}
	for i := range response.Results {
		for j := range response.Results[i].Highlights {
			highlight := &response.Results[i].Highlights[j]
			highlight.Text = sanitizeReasoningSearchHighlightHTML(highlight.Text)
		}
	}
	cachedEntry.Results = response.Results
	if err := runtime.Workflow.SetCachedInitialResponse(sessionID, cachedEntry); err != nil {
		return err
	}
	response.SetFollowupBudget(maxFollowups, 0, maxFollowups)
	if err := runtime.Workflow.SetResponseSnapshot(sessionID, &response); err != nil {
		return err
	}
	runtime.Progress.CompleteRun(sessionID, progressStatus.RunRevision, 0)
	return nil
}

func maybeStartReasoningSearchDraft(ctx context.Context, runtime *llm.Runtime, db *sql.DB, uiLanguage string, sessionID string, deb bool) {
	if ctx.Err() != nil {
		return
	}
	if runtime == nil || runtime.Workflow == nil || runtime.Progress == nil || runtime.DraftConfig == nil || runtime.Services == nil {
		return
	}
	service := runtime.Services[runtime.DraftConfig.Provider]
	if service == nil {
		return
	}

	results, revision, query, ok, err := runtime.Workflow.TryStartDraft(sessionID, reasoningSearchDraftMinInterval, reasoningSearchDraftMinResults)
	if err != nil {
		if !errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			log.Warnf("Reasoning Search draft start failed session=%s: %v", sessionID, err)
		}
		return
	}
	if !ok {
		return
	}

	done, ok := llm.TrackReasoningRunWorker(ctx)
	if !ok {
		runtime.Workflow.FailDraft(sessionID)
		return
	}
	go func() {
		defer done()
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("Reasoning Search draft panic session=%s revision=%d: %v\n%s", sessionID, revision, recovered, debug.Stack())
				runtime.Workflow.FailDraft(sessionID)
			}
		}()
		if err := buildAndStoreReasoningSearchDraft(ctx, runtime, db, service, runtime.DraftConfig, uiLanguage, sessionID, query, revision, results, deb); err != nil {
			runtime.Workflow.FailDraft(sessionID)
			if !errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
				log.Warnf("Reasoning Search draft failed session=%s revision=%d: %v", sessionID, revision, err)
			}
		}
	}()
}

func buildAndStoreReasoningSearchDraft(ctx context.Context, runtime *llm.Runtime, db *sql.DB, service llm.Service, config *llm.ReasoningSearchDraftConfig, uiLanguage string, sessionID string, query string, revision int, candidates []llm.ReasoningSearchResult, deb bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(candidates) == 0 {
		runtime.Workflow.FailDraft(sessionID)
		return nil
	}
	if len(candidates) > 30 {
		candidates = candidates[:30]
	}
	evidenceResultCount := 0
	evidenceItemCount := 0
	for _, candidate := range candidates {
		if len(candidate.LookupEvidence) == 0 {
			continue
		}
		evidenceResultCount++
		evidenceItemCount += len(candidate.LookupEvidence)
	}
	if evidenceItemCount > 0 {
		log.Infof("Reasoning Search draft evidence attached session=%s results=%d evidence_items=%d", sessionID, evidenceResultCount, evidenceItemCount)
	}

	workflowSession, err := runtime.Workflow.Get(sessionID)
	if err != nil {
		return err
	}
	reasoningStage := workflowSession.Stages[llm.ReasoningWorkflowStageReasoning]
	followupsUsed := workflowSession.FollowupCount
	followupsRemaining := reasoningStage.MaxFollowups - followupsUsed
	if followupsRemaining < 0 {
		followupsRemaining = 0
	}
	outputLanguageName := reasoningSearchOutputLanguageName(uiLanguage, query)
	schema, err := llm.GenerateReasoningSearchResponseJSONSchemaForLanguage(outputLanguageName)
	if err != nil {
		return err
	}
	systemMessage := llm.GenerateSystemMessageForReasoningSearch(runtime.Tools.Tools(), reasoningStage.MaxIterations, followupsRemaining)
	systemMessage = llm.AppendReasoningSearchOutputLanguage(systemMessage, outputLanguageName)
	systemMessage = systemMessage + "\n\n" + reasoningSearchDraftInstruction

	input, err := json.Marshal(struct {
		Query   string                          `json:"query"`
		Results []reasoningSearchCandidateInput `json:"results"`
	}{
		Query:   query,
		Results: reasoningSearchCandidateInputs(candidates),
	})
	if err != nil {
		return err
	}

	messages := []llm.LLMBotMessage{
		{
			Role:    "system",
			Content: systemMessage,
		},
	}
	if workflowSession.DraftFollowupSeed != nil {
		messages = append(messages,
			llm.LLMBotMessage{
				Role:    "user",
				Content: workflowSession.DraftFollowupSeed.Query,
			},
			llm.LLMBotMessage{
				Role:    "assistant",
				Content: buildReasoningSearchDraftFollowupSeedAssistantContent(workflowSession.DraftFollowupSeed),
			},
		)
	}
	messages = append(messages, llm.LLMBotMessage{
		Role:    "user",
		Content: string(input),
	})

	response := llm.ReasoningSearchResponse{}
	promptCacheKey := llm.BuildShardedPromptCacheKey(
		fmt.Sprintf("reasoning-search-draft:m=%s:e=%s", config.Model, config.Effort),
		sessionID,
	)
	debug, err := service.GetStructuredOutputWithDebugInfo(ctx, schema, config.Model, &config.MaxTokens, messages, &promptCacheKey, &config.Effort, deb, &response)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	response.Query = query
	response.SetSessionID(sessionID)
	response.SetUsedTools([]string{"elasticsearch_search"})
	response.SetReasoningSteps([]llm.ReasoningSearchReasoningStep{})
	normalizeReasoningSearchNoResults(&response)
	if debug != nil {
		response.UsedTokens = debug.TotalTokens
		if usage := debug.UsageBreakdown(); usage != nil {
			debug.DraftModelUsage = usage
			debug.DraftModelRuns = []llm.ReasoningSearchUsageBreakdown{*usage}
		}
		if deb {
			response.Debug = debug
		}
	}
	mergeReasoningSearchSelectedResultMetadata(&response, candidates)
	if len(response.Results) == 0 {
		runtime.Workflow.FailDraft(sessionID)
		return nil
	}
	response.Results, err = enrichReasoningSearchResults(db, uiLanguage, response.Results)
	if err != nil {
		return err
	}
	if len(response.Results) == 0 {
		runtime.Workflow.FailDraft(sessionID)
		return nil
	}
	response.SetFollowupBudget(reasoningStage.MaxFollowups, followupsUsed, followupsRemaining)

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := runtime.Workflow.FinishDraft(sessionID, revision, &response); err != nil {
		return err
	}
	runtime.Progress.ReportDraftAvailability(sessionID)
	log.Infof("Reasoning Search draft ready session=%s revision=%d results=%d", sessionID, revision, len(response.Results))
	return nil
}

func mergeReasoningSearchSelectedResultMetadata(response *llm.ReasoningSearchResponse, candidates []llm.ReasoningSearchResult) {
	if response == nil || len(response.Results) == 0 {
		return
	}

	byUID := map[string]llm.ReasoningSearchResult{}
	for _, candidate := range candidates {
		uid := strings.TrimSpace(candidate.MDBUID)
		if uid == "" {
			continue
		}
		byUID[uid] = candidate
	}

	merged := make([]llm.ReasoningSearchResult, 0, len(response.Results))
	seen := map[string]bool{}
	for _, selected := range response.Results {
		uid := strings.TrimSpace(selected.MDBUID)
		if uid == "" || seen[uid] {
			continue
		}
		candidate, ok := byUID[uid]
		if !ok {
			continue
		}
		candidate.Reason = strings.TrimSpace(selected.Reason)
		candidate.IsGroupingResult = candidate.IsGroupingResult || selected.IsGroupingResult
		candidate.Origin = llm.ReasoningSearchResultOriginOriginal
		merged = append(merged, candidate)
		seen[uid] = true
	}
	response.Results = merged
	populateReasoningSearchHighlightsFromEvidence(response, candidates, nil)
}

func populateReasoningSearchHighlightsFromEvidence(response *llm.ReasoningSearchResponse, candidates []llm.ReasoningSearchResult, evidenceByUID map[string][]llm.ReasoningSearchResultEvidence) {
	if response == nil || len(response.Results) == 0 {
		return
	}
	byUID := map[string]llm.ReasoningSearchResult{}
	for _, candidate := range candidates {
		uid := strings.TrimSpace(candidate.MDBUID)
		if uid != "" {
			byUID[uid] = candidate
		}
	}
	for i := range response.Results {
		uid := strings.TrimSpace(response.Results[i].MDBUID)
		candidate := byUID[uid]
		if len(candidate.LookupEvidence) == 0 && len(evidenceByUID[uid]) > 0 {
			candidate.LookupEvidence = append([]llm.ReasoningSearchResultEvidence(nil), evidenceByUID[uid]...)
		}
		response.Results[i].Highlights = compactReasoningSearchHighlightsForDisplay(
			buildReasoningSearchHighlightsFromEvidence(candidate, response.Query, response.Results[i].Reason),
			response.Query,
			response.Results[i].Reason,
		)
		response.Results[i].LookupEvidence = nil
	}
}

func buildReasoningSearchHighlightsFromEvidence(result llm.ReasoningSearchResult, query string, reason string) []llm.ReasoningSearchHighlight {
	candidates := []reasoningSearchHighlightCandidate{}
	seen := map[string]bool{}
	add := func(field string, value string, fromLookupEvidence bool) {
		field = strings.TrimSpace(field)
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		candidates = append(candidates, reasoningSearchHighlightCandidate{
			Field:              field,
			Text:               value,
			FromLookupEvidence: fromLookupEvidence,
			OriginalPos:        len(candidates),
		})
	}
	for _, highlight := range result.Highlights {
		add(highlight.Field, highlight.Text, false)
	}
	for _, evidence := range result.LookupEvidence {
		text := evidence.SupportingSnippet
		if strings.TrimSpace(text) == "" {
			text = evidence.Content
		}
		add("content", html.EscapeString(text), true) // 'content' is the field name for evidence highlights
	}
	return rankReasoningSearchHighlights(candidates, query, reason)
}

type reasoningSearchHighlightCandidate struct {
	Field              string
	Text               string
	FromLookupEvidence bool
	OriginalPos        int
}

func rankReasoningSearchHighlights(candidates []reasoningSearchHighlightCandidate, query string, reason string) []llm.ReasoningSearchHighlight {
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		leftScore := reasoningSearchHighlightScore(candidates[i], query, reason)
		rightScore := reasoningSearchHighlightScore(candidates[j], query, reason)
		if leftScore == rightScore {
			return candidates[i].OriginalPos < candidates[j].OriginalPos
		}
		return leftScore > rightScore
	})
	highlights := make([]llm.ReasoningSearchHighlight, 0, len(candidates))
	for _, candidate := range candidates {
		highlights = append(highlights, llm.ReasoningSearchHighlight{
			Field: candidate.Field,
			Text:  candidate.Text,
		})
	}
	return highlights
}

func reasoningSearchHighlightScore(candidate reasoningSearchHighlightCandidate, query string, reason string) int {
	visibleText := visibleHighlightText(candidate.Text)
	score := utf8.RuneCountInString(visibleText)
	if score > 240 {
		score = 240
	}
	emTextRunes, emSegments := emphasizedHighlightStats(candidate.Text)
	score += emTextRunes * 3
	if emTextRunes > 2 {
		score += emSegments * 8
	} else if emTextRunes > 0 {
		score -= 20
	}
	if candidate.FromLookupEvidence {
		score += 1000
	}
	score += reasoningSearchHighlightMatchScore(visibleText, query, 40)
	score += reasoningSearchHighlightMatchScore(visibleText, reason, 25)
	for _, phrase := range extractQuotedPhrases(reason) {
		if strings.Contains(visibleText, phrase) {
			score += 200
		}
	}
	return score
}

func emphasizedHighlightStats(value string) (int, int) {
	textRunes := 0
	segments := 0
	inEm := false
	for i := 0; i < len(value); {
		if strings.HasPrefix(value[i:], "<em>") {
			if !inEm {
				segments++
			}
			inEm = true
			i += len("<em>")
			continue
		}
		if strings.HasPrefix(value[i:], "</em>") {
			inEm = false
			i += len("</em>")
			continue
		}
		_, size := utf8.DecodeRuneInString(value[i:])
		if inEm {
			textRunes++
		}
		i += size
	}
	return textRunes, segments
}

func compactReasoningSearchHighlightsForDisplay(highlights []llm.ReasoningSearchHighlight, query string, reason string) []llm.ReasoningSearchHighlight {
	if len(highlights) == 0 {
		return nil
	}
	items := make([]llm.ReasoningSearchHighlight, 0, reasoningSearchDisplayHighlightMaxItems)
	for _, highlight := range highlights {
		highlight.Text = truncateHighlightForDisplay(highlight.Text, reasoningSearchDisplayHighlightMaxRunes, query, reason)
		highlight.Text = sanitizeReasoningSearchHighlightHTML(highlight.Text)
		if strings.TrimSpace(visibleHighlightText(highlight.Text)) == "" {
			continue
		}
		items = addDistinctReasoningSearchDisplayHighlight(items, highlight)
		if len(items) >= reasoningSearchDisplayHighlightMaxItems {
			continue
		}
	}
	return items
}

var reasoningSearchHighlightEmTags = regexp.MustCompile(`</?em>`)

func sanitizeReasoningSearchHighlightHTML(value string) string {
	var b strings.Builder
	start := 0
	for _, match := range reasoningSearchHighlightEmTags.FindAllStringIndex(value, -1) {
		// Normalize entities before escaping so cached highlights are not double-escaped.
		b.WriteString(html.EscapeString(html.UnescapeString(value[start:match[0]])))
		b.WriteString(value[match[0]:match[1]])
		start = match[1]
	}
	b.WriteString(html.EscapeString(html.UnescapeString(value[start:])))
	// Quotes are safe in text nodes; keep punctuation readable for text-rendering clients.
	text := strings.ReplaceAll(b.String(), "&#34;", `"`)
	return strings.ReplaceAll(text, "&#39;", "'")
}

func addDistinctReasoningSearchDisplayHighlight(items []llm.ReasoningSearchHighlight, candidate llm.ReasoningSearchHighlight) []llm.ReasoningSearchHighlight {
	candidateText := normalizeReasoningSearchDisplayHighlight(candidate.Text)
	if candidateText == "" {
		return items
	}
	candidateRunes := utf8.RuneCountInString(candidateText)
	for i, item := range items {
		itemText := normalizeReasoningSearchDisplayHighlight(item.Text)
		if itemText == "" {
			continue
		}
		itemContainsCandidate := strings.Contains(itemText, candidateText)
		candidateContainsItem := strings.Contains(candidateText, itemText)
		if !itemContainsCandidate && !candidateContainsItem {
			continue
		}
		// ES highlights and lookup snippets can quote the same sentence with
		// different fields/emphasis. Keep the more informative visible text.
		if candidateContainsItem && candidateRunes > utf8.RuneCountInString(itemText) {
			items[i] = candidate
		}
		return items
	}
	if len(items) >= reasoningSearchDisplayHighlightMaxItems {
		return items
	}
	return append(items, candidate)
}

func normalizeReasoningSearchDisplayHighlight(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(visibleHighlightText(value)), " "))
}

func visibleHighlightRuneCount(value string) int {
	return utf8.RuneCountInString(visibleHighlightText(value))
}

func visibleHighlightText(value string) string {
	var b strings.Builder
	count := 0
	inTag := false
	for _, r := range value {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
			count++
		}
	}
	if count == 0 {
		return ""
	}
	return b.String()
}

func reasoningSearchHighlightMatchScore(text string, source string, perToken int) int {
	score := 0
	for _, token := range tokenizeReasoningSearchHighlightText(source) {
		if strings.Contains(text, token) {
			score += perToken
		}
	}
	return score
}

func tokenizeReasoningSearchHighlightText(value string) []string {
	parts := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	tokens := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		if utf8.RuneCountInString(part) <= 2 || seen[part] {
			continue
		}
		seen[part] = true
		tokens = append(tokens, part)
	}
	return tokens
}

func extractQuotedPhrases(value string) []string {
	phrases := []string{}
	seen := map[string]bool{}
	for _, pair := range [][2]string{{`"`, `"`}, {"“", "”"}, {"„", "”"}} {
		start := 0
		for {
			left := strings.Index(value[start:], pair[0])
			if left < 0 {
				break
			}
			left += start + len(pair[0])
			right := strings.Index(value[left:], pair[1])
			if right < 0 {
				break
			}
			phrase := strings.TrimSpace(value[left : left+right])
			if utf8.RuneCountInString(phrase) > 2 && !seen[phrase] {
				seen[phrase] = true
				phrases = append(phrases, phrase)
			}
			start = left + right + len(pair[1])
		}
	}
	return phrases
}

func truncateHighlightForDisplay(value string, maxRunes int, query string, reason string) string {
	value = strings.TrimSpace(value)
	if value == "" || maxRunes <= 0 || visibleHighlightRuneCount(value) <= maxRunes {
		return value
	}

	// Long lookup snippets can contain the useful sentence far from the start.
	// Prefer a window around a relevance anchor; keep prefix truncation only
	// when there is no reliable query/reason/emphasis signal.
	visibleText := visibleHighlightText(value)
	visibleRunes := utf8.RuneCountInString(visibleText)
	anchor, matchRunes, ok := bestReasoningSearchHighlightAnchor(value, visibleText, query, reason)
	if !ok {
		return truncateHighlightPrefixForDisplay(value, maxRunes)
	}

	start := anchor - maxRunes/3
	if start < 0 {
		start = 0
	}
	if matchRunes > maxRunes {
		matchRunes = maxRunes
	}
	if start+maxRunes < anchor+matchRunes {
		start = anchor + matchRunes - maxRunes
	}
	if start+maxRunes > visibleRunes {
		start = visibleRunes - maxRunes
	}
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > visibleRunes {
		end = visibleRunes
	}
	ret := truncateHighlightWindowForDisplay(value, start, end)
	return ret
}

func truncateHighlightPrefixForDisplay(value string, maxRunes int) string {
	var b strings.Builder
	visible := 0
	openEm := 0
	truncated := false

	for i := 0; i < len(value); {
		if value[i] == '<' {
			end := strings.IndexByte(value[i:], '>')
			if end < 0 {
				break
			}
			tag := value[i : i+end+1]
			b.WriteString(tag)
			switch tag {
			case "<em>":
				openEm++
			case "</em>":
				if openEm > 0 {
					openEm--
				}
			}
			i += end + 1
			continue
		}

		r, size := utf8.DecodeRuneInString(value[i:])
		if r == utf8.RuneError && size == 0 {
			break
		}
		if visible >= maxRunes {
			truncated = true
			break
		}
		b.WriteRune(r)
		visible++
		i += size
	}

	result := strings.TrimSpace(b.String())
	if truncated {
		result = strings.TrimRight(result, " ,;:.!?")
	}
	for openEm > 0 {
		result += "</em>"
		openEm--
	}
	return result
}

type reasoningSearchHighlightAnchor struct {
	Position   int
	MatchRunes int
	Score      int
}

func bestReasoningSearchHighlightAnchor(rawText string, visibleText string, query string, reason string) (int, int, bool) {
	visibleLower := strings.ToLower(visibleText)
	best := reasoningSearchHighlightAnchor{Position: -1}
	consider := func(needle string, score int) {
		needle = strings.TrimSpace(strings.ToLower(needle))
		if utf8.RuneCountInString(needle) <= 2 {
			return
		}
		idx := strings.Index(visibleLower, needle)
		if idx < 0 {
			return
		}
		position := utf8.RuneCountInString(visibleLower[:idx])
		matchRunes := utf8.RuneCountInString(needle)
		score += matchRunes
		if best.Position < 0 || score > best.Score || (score == best.Score && position < best.Position) {
			best = reasoningSearchHighlightAnchor{Position: position, MatchRunes: matchRunes, Score: score}
		}
	}

	// Ranking priority mirrors what makes a highlight useful to the user:
	// phrases explicitly cited by the model reason, then query terms, then
	// reason terms, and finally meaningful existing <em> emphasis.
	for _, phrase := range extractQuotedPhrases(reason) {
		consider(phrase, 1000)
	}
	for _, token := range tokenizeReasoningSearchHighlightText(query) {
		consider(token, 700)
	}
	for _, token := range tokenizeReasoningSearchHighlightText(reason) {
		consider(token, 400)
	}
	for _, anchor := range meaningfulEmphasisAnchors(rawText) {
		if best.Position < 0 || anchor.Score > best.Score || (anchor.Score == best.Score && anchor.Position < best.Position) {
			best = anchor
		}
	}
	if best.Position < 0 {
		return 0, 0, false
	}
	return best.Position, best.MatchRunes, true
}

func meaningfulEmphasisAnchors(value string) []reasoningSearchHighlightAnchor {
	anchors := []reasoningSearchHighlightAnchor{}
	inEm := false
	visible := 0
	start := 0
	length := 0
	for i := 0; i < len(value); {
		switch {
		case strings.HasPrefix(value[i:], "<em>"):
			inEm = true
			start = visible
			length = 0
			i += len("<em>")
			continue
		case strings.HasPrefix(value[i:], "</em>"):
			// Ignore tiny emphasized linking words such as "עם"; they make poor
			// display anchors and already receive a low score during ranking.
			if inEm && length > 2 {
				anchors = append(anchors, reasoningSearchHighlightAnchor{
					Position:   start,
					MatchRunes: length,
					Score:      300 + length,
				})
			}
			inEm = false
			i += len("</em>")
			continue
		}
		_, size := utf8.DecodeRuneInString(value[i:])
		if size == 0 {
			break
		}
		visible++
		if inEm {
			length++
		}
		i += size
	}
	if inEm && length > 2 {
		anchors = append(anchors, reasoningSearchHighlightAnchor{
			Position:   start,
			MatchRunes: length,
			Score:      300 + length,
		})
	}
	return anchors
}

func truncateHighlightWindowForDisplay(value string, startVisible int, endVisible int) string {
	var b strings.Builder
	visible := 0
	inEm := false
	emOpenedInWindow := false
	windowStarted := false

	// Window boundaries are counted on visible text, but the raw value may
	// contain <em> tags. Re-open/close emphasis as needed so the client receives
	// valid markup even when the cut starts or ends inside an emphasized span.
	for i := 0; i < len(value); {
		if strings.HasPrefix(value[i:], "<em>") {
			inEm = true
			if windowStarted && visible < endVisible {
				b.WriteString("<em>")
				emOpenedInWindow = true
			}
			i += len("<em>")
			continue
		}
		if strings.HasPrefix(value[i:], "</em>") {
			if windowStarted && visible <= endVisible && emOpenedInWindow {
				b.WriteString("</em>")
				emOpenedInWindow = false
			}
			inEm = false
			i += len("</em>")
			continue
		}
		r, size := utf8.DecodeRuneInString(value[i:])
		if size == 0 {
			break
		}
		if visible >= endVisible {
			break
		}
		if visible >= startVisible {
			if !windowStarted {
				windowStarted = true
				if inEm {
					b.WriteString("<em>")
					emOpenedInWindow = true
				}
			}
			b.WriteRune(r)
		}
		visible++
		i += size
	}

	result := strings.TrimSpace(b.String())
	result = strings.Trim(result, " ,;:.!?")
	if emOpenedInWindow {
		result += "</em>"
	}
	return result
}

type reasoningSearchCandidateInput struct {
	MDBUID           string                              `json:"mdb_uid"`
	ResultType       string                              `json:"result_type"`
	Title            string                              `json:"title"`
	Description      string                              `json:"description,omitempty"`
	ContentType      string                              `json:"content_type"`
	ProgramName      string                              `json:"program_name,omitempty"`
	Lecturers        []llm.ReasoningSearchLecturer       `json:"lecturers,omitempty"`
	Date             string                              `json:"date,omitempty"`
	OriginalLanguage string                              `json:"original_language,omitempty"`
	Reason           string                              `json:"reason,omitempty"`
	SearchHighlights []string                            `json:"search_highlights,omitempty"`
	IsGroupingResult bool                                `json:"is_grouping_result"`
	LookupEvidence   []llm.ReasoningSearchResultEvidence `json:"lookup_evidence,omitempty"`
}

func reasoningSearchCandidateInputs(results []llm.ReasoningSearchResult) []reasoningSearchCandidateInput {
	items := make([]reasoningSearchCandidateInput, 0, len(results))
	for _, result := range results {
		items = append(items, reasoningSearchCandidateInput{
			MDBUID:           result.MDBUID,
			ResultType:       result.ResultType,
			Title:            result.Title,
			Description:      result.Description,
			ContentType:      result.ContentType,
			ProgramName:      result.ProgramName,
			Lecturers:        append([]llm.ReasoningSearchLecturer(nil), result.Lecturers...),
			Date:             result.Date,
			OriginalLanguage: result.OriginalLanguage,
			Reason:           result.Reason,
			SearchHighlights: llm.GetReasoningSearchHighlightSnippetTexts(result.Highlights),
			IsGroupingResult: result.IsGroupingResult,
			LookupEvidence:   append([]llm.ReasoningSearchResultEvidence(nil), result.LookupEvidence...),
		})
	}
	return items
}

func normalizeReasoningSearchNoResults(response *llm.ReasoningSearchResponse) {
	if response == nil {
		return
	}
	// no_results is only an intentional empty-result state. If a model returns
	// results as well, prefer the concrete results and clear the flag.
	if response.NoResults && len(response.Results) > 0 {
		response.NoResults = false
	}
	if response.NoResults {
		response.Summary = nil
	}
}

func rapidCollectedResults(session *llm.ReasoningWorkflowSession) []llm.ReasoningSearchResult {
	if session == nil {
		return nil
	}
	results := append([]llm.ReasoningSearchResult(nil), session.PartialResults...)
	if session.PartialLookupEvidence == nil {
		return results
	}
	for i := range results {
		uid := strings.TrimSpace(results[i].MDBUID)
		if uid == "" {
			continue
		}
		results[i].LookupEvidence = append([]llm.ReasoningSearchResultEvidence(nil), session.PartialLookupEvidence[uid]...)
	}
	return results
}

type reasoningSearchPreviousResponseContext struct {
	Query   string                              `json:"query"`
	Summary string                              `json:"summary"`
	Results []reasoningSearchPreviousResultItem `json:"results"`
}

type reasoningSearchPreviousResultItem struct {
	MDBUID           string `json:"mdb_uid"`
	ResultType       string `json:"result_type"`
	Title            string `json:"title"`
	ContentType      string `json:"content_type"`
	Reason           string `json:"reason"`
	IsGroupingResult bool   `json:"is_grouping_result"`
}

func buildReasoningSearchPreviousResponseContext(response *llm.ReasoningSearchResponse) *reasoningSearchPreviousResponseContext {
	if response == nil {
		return nil
	}
	summary := ""
	if response.Summary != nil {
		summary = *response.Summary
	}
	context := &reasoningSearchPreviousResponseContext{
		Query:   response.Query,
		Summary: summary,
		Results: make([]reasoningSearchPreviousResultItem, 0, len(response.Results)),
	}
	for _, result := range response.Results {
		context.Results = append(context.Results, reasoningSearchPreviousResultItem{
			MDBUID:           result.MDBUID,
			ResultType:       result.ResultType,
			Title:            result.Title,
			ContentType:      result.ContentType,
			Reason:           result.Reason,
			IsGroupingResult: result.IsGroupingResult,
		})
	}
	return context
}

func startRapidClassificationWorker(ctx context.Context, runtime *llm.Runtime, sessionID string, query string, uiLanguage string, deb bool) (func(string), func()) {
	updates := make(chan struct{}, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("Rapid Reasoning Search classifier panic session=%s: %v\n%s", sessionID, recovered, debug.Stack())
			}
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-updates:
				if err := ensureRapidClassifications(ctx, runtime, sessionID, query, uiLanguage, deb); err != nil && ctx.Err() == nil {
					log.Warnf("Rapid Reasoning Search preview classification failed session=%s: %v", sessionID, err)
				}
			}
		}
	}()
	// Coalesce tool notifications without blocking gathering or status polling.
	schedule := func(string) {
		select {
		case updates <- struct{}{}:
		default:
		}
	}
	var once sync.Once
	return schedule, func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

func ensureRapidClassifications(ctx context.Context, runtime *llm.Runtime, sessionID string, query string, uiLanguage string, deb bool) error {
	if runtime == nil || runtime.Workflow == nil || runtime.RapidConfig == nil {
		return errors.New("rapid classifier workflow is not initialized")
	}
	session, err := runtime.Workflow.Get(sessionID)
	if err != nil {
		return err
	}
	if !session.Rapid || len(session.PartialResults) == 0 {
		return nil
	}
	stage, ok := session.Stages[llm.ReasoningWorkflowStageRapidClassifier]
	if !ok {
		stage = llm.ReasoningWorkflowStageSession{
			Provider:        runtime.RapidConfig.Classifier.Provider,
			Model:           runtime.RapidConfig.Classifier.Model,
			ReasoningEffort: runtime.RapidConfig.Classifier.Effort,
			MaxTokens:       runtime.RapidConfig.Classifier.MaxTokens,
		}
	}
	service := runtime.Services[stage.Provider]
	if service == nil {
		return errors.New("rapid classifier llm service is not initialized")
	}

	pending := rapidClassificationPendingCandidates(session)
	if len(pending) == 0 {
		return nil
	}
	outputLanguageName := reasoningSearchOutputLanguageName(uiLanguage, query)
	classifierSystemMessage := llm.AppendReasoningSearchOutputLanguage(
		fmt.Sprintf(llm.ReasoningSearchRapidClassificationInstructionMask, llm.GeneralReasoningSearchBaseInstruction),
		outputLanguageName,
	)
	for start := 0; start < len(pending); start += reasoningSearchRapidClassificationBatchSize {
		classifications := []llm.ReasoningSearchRapidClassification{}
		runs := []llm.ReasoningSearchUsageBreakdown{}
		end := start + reasoningSearchRapidClassificationBatchSize
		if end > len(pending) {
			end = len(pending)
		}
		batch := pending[start:end]
		classifyBatch := func(candidates []llm.ReasoningSearchResult) (rapidClassificationResponse, *llm.ReasoningSearchDebugInfo, error) {
			payload := struct {
				Query            string                                  `json:"query"`
				PreviousResponse *reasoningSearchPreviousResponseContext `json:"previous_response,omitempty"`
				Results          []reasoningSearchCandidateInput         `json:"results"`
			}{
				Query:            query,
				PreviousResponse: buildReasoningSearchPreviousResponseContext(session.RapidFollowupSeed),
				Results:          reasoningSearchCandidateInputs(candidates),
			}
			var input bytes.Buffer
			encoder := json.NewEncoder(&input)
			encoder.SetEscapeHTML(false)
			if err := encoder.Encode(payload); err != nil {
				return rapidClassificationResponse{}, nil, err
			}
			promptCacheKey := llm.BuildShardedPromptCacheKey(
				fmt.Sprintf("reasoning-search-rapid-classifier:m=%s:e=%s", stage.Model, stage.ReasoningEffort),
				sessionID,
			)
			response := rapidClassificationResponse{}
			var debug *llm.ReasoningSearchDebugInfo
			var err error
			// One retry when the model returns unparseable JSON (code fences, an unescaped quote such as in רב"ש):
			// a malformed batch must not fail the whole run. Provider errors and cancellation are not retried here.
			for attempt := 1; attempt <= reasoningSearchRapidClassificationAttempts; attempt++ {
				response = rapidClassificationResponse{}
				debug, err = service.GetStructuredOutputWithDebugInfo(
					ctx,
					llm.ReasoningSearchRapidClassificationResponseJSONSchema,
					stage.Model,
					&stage.MaxTokens,
					[]llm.LLMBotMessage{
						{Role: "system", Content: classifierSystemMessage},
						{Role: "user", Content: strings.TrimSpace(input.String())},
					},
					&promptCacheKey,
					&stage.ReasoningEffort,
					deb,
					&response,
				)
				if err == nil || !llm.IsInvalidStructuredOutput(err) || ctx.Err() != nil || attempt == reasoningSearchRapidClassificationAttempts {
					break
				}
				log.Warnf("Rapid Reasoning Search classifier returned invalid JSON session=%s attempt=%d, retrying: %v", sessionID, attempt, err)
			}
			return response, debug, err
		}
		response, debug, err := classifyBatch(batch)
		if err != nil {
			return err
		}
		if usage := rapidMainModelUsage(debug); usage != nil {
			runs = append(runs, *usage)
		}
		// The model sometimes stops after the first item of a batch. Ask once more for the candidates it skipped;
		// candidates still missing after that fall back to not_relevant below.
		if skipped := rapidClassificationSkippedCandidates(batch, response.Results); len(skipped) > 0 && ctx.Err() == nil {
			log.Infof("Rapid Reasoning Search classifier skipped candidates session=%s batch=%d skipped=%d, asking again", sessionID, len(batch), len(skipped))
			retryResponse, retryDebug, retryErr := classifyBatch(skipped)
			if retryErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				log.Warnf("Rapid Reasoning Search classifier retry for skipped candidates failed session=%s: %v", sessionID, retryErr)
			} else {
				response.Results = append(response.Results, retryResponse.Results...)
			}
			if usage := rapidMainModelUsage(retryDebug); usage != nil {
				runs = append(runs, *usage)
			}
		}
		evidenceRevisions := map[string]int{}
		var candidatesByUID map[string]llm.ReasoningSearchResult
		if deb {
			candidatesByUID = map[string]llm.ReasoningSearchResult{}
		}
		for _, candidate := range batch {
			uid := strings.TrimSpace(candidate.MDBUID)
			evidenceRevisions[uid] = session.PartialLookupEvidenceRevisions[uid]
			if deb {
				candidatesByUID[uid] = candidate
			}
		}
		classifiedUIDs := map[string]bool{}
		for _, item := range response.Results {
			item.MDBUID = strings.TrimSpace(item.MDBUID)
			evidenceRevision, ok := evidenceRevisions[item.MDBUID]
			if !ok {
				continue
			}
			item.Relevance = normalizeRapidRelevance(item.Relevance)
			item.EvidenceRevision = evidenceRevision
			if item.MDBUID == "" || item.Relevance == "" {
				continue
			}
			classifiedUIDs[item.MDBUID] = true
			if deb {
				logRapidClassificationDecision(sessionID, candidatesByUID[item.MDBUID], item, true)
			}
			classifications = append(classifications, item)
		}
		for _, candidate := range batch {
			uid := strings.TrimSpace(candidate.MDBUID)
			if uid == "" || classifiedUIDs[uid] {
				continue
			}
			item := llm.ReasoningSearchRapidClassification{
				MDBUID:           uid,
				Relevance:        "not_relevant",
				EvidenceRevision: evidenceRevisions[uid],
			}
			if deb {
				logRapidClassificationDecision(sessionID, candidate, item, false)
			}
			classifications = append(classifications, item)
		}
		scoreRapidClassificationsSemantically(ctx, runtime.RapidEmbedder, sessionID, query, batch, classifications)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := runtime.Workflow.SetRapidClassifications(sessionID, classifications, runs, session.RunRevision); err != nil {
			return err
		}
	}
	return nil
}

// rapidClassificationSkippedCandidates returns the batch candidates the classifier did not return.
func rapidClassificationSkippedCandidates(batch []llm.ReasoningSearchResult, returned []llm.ReasoningSearchRapidClassification) []llm.ReasoningSearchResult {
	returnedUIDs := map[string]bool{}
	for _, item := range returned {
		if normalizeRapidRelevance(item.Relevance) != "" {
			returnedUIDs[strings.TrimSpace(item.MDBUID)] = true
		}
	}
	skipped := []llm.ReasoningSearchResult{}
	for _, candidate := range batch {
		uid := strings.TrimSpace(candidate.MDBUID)
		if uid != "" && !returnedUIDs[uid] {
			skipped = append(skipped, candidate)
		}
	}
	return skipped
}

func rapidClassificationPendingCandidates(session *llm.ReasoningWorkflowSession) []llm.ReasoningSearchResult {
	if session == nil {
		return nil
	}
	pending := []llm.ReasoningSearchResult{}
	for _, result := range rapidCollectedResults(session) {
		uid := strings.TrimSpace(result.MDBUID)
		if uid == "" {
			continue
		}
		// Reclassify only when new AI lookup evidence arrived for this result.
		evidenceRevision := session.PartialLookupEvidenceRevisions[uid]
		classification, ok := session.RapidClassifications[uid]
		if ok && classification.EvidenceRevision == evidenceRevision {
			continue
		}
		pending = append(pending, result)
	}
	return pending
}

func logRapidClassificationDecision(sessionID string, result llm.ReasoningSearchResult, classification llm.ReasoningSearchRapidClassification, returnedByClassifier bool) {
	const yellow = "\033[33m"
	const reset = "\033[0m"
	source := "classifier"
	if !returnedByClassifier {
		source = "omitted_by_classifier_fallback"
	}
	log.Infof("%sRapid classifier decision source=%s session=%s uid=%s relevance=%s content_type=%s title=%q reason=%q%s",
		yellow,
		source,
		sessionID,
		classification.MDBUID,
		classification.Relevance,
		result.ContentType,
		result.Title,
		classification.Reason,
		reset,
	)
}

func normalizeRapidRelevance(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "highly_relevant", "relevant", "can_be_relevant", "not_relevant":
		return value
	default:
		return ""
	}
}

func buildRapidVisibleResults(db *sql.DB, uiLanguage string, session *llm.ReasoningWorkflowSession) ([]llm.ReasoningSearchResult, error) {
	if session == nil {
		return nil, nil
	}
	results := []llm.ReasoningSearchResult{}
	for _, candidate := range rapidCollectedResults(session) {
		uid := strings.TrimSpace(candidate.MDBUID)
		classification, ok := session.RapidClassifications[uid]
		if !ok || rapidRelevanceRank(classification.Relevance) == 0 {
			continue
		}
		candidate.Reason = strings.TrimSpace(classification.Reason)
		candidate.Relevance = classification.Relevance
		candidate.Origin = llm.ReasoningSearchResultOriginOriginal
		results = append(results, candidate)
	}
	if db != nil && len(results) > 0 {
		var err error
		results, err = enrichReasoningSearchResults(db, uiLanguage, results)
		if err != nil {
			return nil, err
		}
	}
	// Only accessible results count toward the good-result threshold.
	results = filterRapidVisibleResults(results, session.RapidClassifications)
	sortRapidVisibleResults(results, session.RapidClassifications, uiLanguage)
	response := &llm.ReasoningSearchResponse{Results: results}
	populateReasoningSearchHighlightsFromEvidence(response, results, session.PartialLookupEvidence)
	return response.Results, nil
}

func filterRapidVisibleResults(results []llm.ReasoningSearchResult, classifications map[string]llm.ReasoningSearchRapidClassification) []llm.ReasoningSearchResult {
	goodCount := 0
	for _, result := range results {
		if rapidRelevanceRank(classifications[result.MDBUID].Relevance) >= 2 {
			goodCount++
		}
	}
	if goodCount < reasoningSearchRapidGoodResultsThreshold {
		return results
	}

	// When there are enough clearly relevant results, possible matches add noise
	// more than value. Keep them only for sparse result sets.
	filtered := results[:0]
	for _, result := range results {
		if rapidRelevanceRank(classifications[result.MDBUID].Relevance) > 1 {
			filtered = append(filtered, result)
		}
	}
	return filtered
}

func sortRapidVisibleResults(results []llm.ReasoningSearchResult, classifications map[string]llm.ReasoningSearchRapidClassification, uiLanguage string) {
	sort.SliceStable(results, func(i, j int) bool {
		leftRelevance := rapidRelevanceRank(classifications[results[i].MDBUID].Relevance)
		rightRelevance := rapidRelevanceRank(classifications[results[j].MDBUID].Relevance)
		if leftRelevance != rightRelevance {
			return leftRelevance > rightRelevance
		}

		// Inside a label: query–candidate similarity when available (see reasoning_search_rapid_semantic.go).
		// Scored results go first so the order stays consistent if one batch could not be scored.
		left, right := classifications[results[i].MDBUID], classifications[results[j].MDBUID]
		if left.HasSemanticScore != right.HasSemanticScore {
			return left.HasSemanticScore
		}
		if left.HasSemanticScore && left.SemanticScore != right.SemanticScore {
			return left.SemanticScore > right.SemanticScore
		}

		leftScore := rapidResultSortScore(results[i], uiLanguage)
		rightScore := rapidResultSortScore(results[j], uiLanguage)
		if leftScore != rightScore {
			return leftScore > rightScore
		}

		return false
	})
}

const (
	rapidVideoProgramChapterBoost = 4
	rapidLikutimBoost             = 2
	rapidClipBoost                = 4
	rapidLookupEvidenceBoost      = 2
	rapidBaalSulamArticleBoost    = 5
	rapidConnectingSourceBoost    = 2
	rapidLanguageBoost            = 3
	rapidElMundoPenalty           = 3

	rapidDateBoostUpTo3Years  = 3
	rapidDateBoostUpTo8Years  = 2
	rapidDateBoostUpTo15Years = 1
)

func rapidResultSortScore(result llm.ReasoningSearchResult, uiLanguage string) int {
	score := 0

	// These are only tie-breakers inside the same classifier relevance bucket.
	// We slightly prefer user-friendly video chapters, clips, likutim, recent
	// material, results backed by AI lookup evidence, native-language content,
	// Baal HaSulam articles, and "Connecting to Source" chapters. "The World"
	// chapters are de-prioritized outside Spanish UI because that collection is
	// usually Spanish-oriented.
	switch result.ContentType {
	case consts.CT_VIDEO_PROGRAM_CHAPTER:
		score += rapidVideoProgramChapterBoost
	case consts.CT_LIKUTIM:
		score += rapidLikutimBoost
	case consts.CT_CLIP:
		score += rapidClipBoost
	}
	if len(result.LookupEvidence) > 0 {
		score += rapidLookupEvidenceBoost
	}
	if result.BaalSulamArticle {
		score += rapidBaalSulamArticleBoost
	}
	if result.ConnectingSource {
		score += rapidConnectingSourceBoost
	}
	score += rapidResultDateBoost(result.Date)

	uiLanguage = strings.ToLower(strings.TrimSpace(uiLanguage))
	if uiLanguage != "" && strings.EqualFold(strings.TrimSpace(result.OriginalLanguage), uiLanguage) {
		score += rapidLanguageBoost
	}
	if uiLanguage != "" && uiLanguage != consts.LANG_SPANISH && result.CollectionUID == consts.PROGRAM_COLLECTION_EL_MUNDO {
		score -= rapidElMundoPenalty
	}

	return score
}

func rapidResultDateBoost(value string) int {
	date, err := time.Parse("2006-01-02", strings.TrimSpace(value))
	if err != nil {
		return 0
	}
	age := time.Now().Year() - date.Year()
	if age < 0 {
		age = 0
	}
	switch {
	case age <= 3:
		return rapidDateBoostUpTo3Years
	case age <= 8:
		return rapidDateBoostUpTo8Years
	case age <= 15:
		return rapidDateBoostUpTo15Years
	default:
		return 0
	}
}

func rapidRelevanceRank(value string) int {
	switch normalizeRapidRelevance(value) {
	case "highly_relevant":
		return 3
	case "relevant":
		return 2
	case "can_be_relevant":
		return 1
	default:
		return 0
	}
}

func rapidMainModelUsage(debug *llm.ReasoningSearchDebugInfo) *llm.ReasoningSearchUsageBreakdown {
	if debug == nil {
		return nil
	}
	if debug.MainModelUsage != nil {
		usage := *debug.MainModelUsage
		return &usage
	}
	return debug.UsageBreakdown()
}

func aggregateReasoningSearchUsageBreakdownsForAPI(usages []llm.ReasoningSearchUsageBreakdown) *llm.ReasoningSearchUsageBreakdown {
	if len(usages) == 0 {
		return nil
	}
	total := usages[0]
	for _, usage := range usages[1:] {
		total.TotalTokens += usage.TotalTokens
		total.InputTokens += usage.InputTokens
		total.CachedInputTokens += usage.CachedInputTokens
		total.CacheWriteTokens += usage.CacheWriteTokens
		total.UncachedInputTokens += usage.UncachedInputTokens
		total.OutputTokens += usage.OutputTokens
		total.ReasoningTokens += usage.ReasoningTokens
		total.EstimatedInputCostUSD += usage.EstimatedInputCostUSD
		total.EstimatedCachedInputCostUSD += usage.EstimatedCachedInputCostUSD
		total.EstimatedCacheWriteCostUSD += usage.EstimatedCacheWriteCostUSD
		total.EstimatedOutputCostUSD += usage.EstimatedOutputCostUSD
		total.EstimatedCostUSD += usage.EstimatedCostUSD
		total.PricingConfigured = total.PricingConfigured && usage.PricingConfigured
	}
	return &total
}

func finalizeRapidReasoningSearch(ctx context.Context, runtime *llm.Runtime, session *llm.ReasoningWorkflowSession, r ReasoningSearchRequest, outputLanguageName string, candidates []llm.ReasoningSearchResult) (llm.ReasoningSearchResponse, *llm.ReasoningSearchDebugInfo, int64, error) {
	if runtime == nil || runtime.RapidConfig == nil {
		return llm.ReasoningSearchResponse{}, nil, 0, errors.New("rapid finalizer workflow is not initialized")
	}
	stage, ok := session.Stages[llm.ReasoningWorkflowStageRapidFinalizer]
	if !ok {
		stage = llm.ReasoningWorkflowStageSession{
			Provider:        runtime.RapidConfig.Finalizer.Provider,
			Model:           runtime.RapidConfig.Finalizer.Model,
			ReasoningEffort: runtime.RapidConfig.Finalizer.Effort,
			MaxTokens:       runtime.RapidConfig.Finalizer.MaxTokens,
		}
	}
	service := runtime.Services[stage.Provider]
	if service == nil {
		return llm.ReasoningSearchResponse{}, nil, 0, errors.New("rapid finalizer llm service is not initialized")
	}
	payload := struct {
		Query            string                                  `json:"query"`
		PreviousResponse *reasoningSearchPreviousResponseContext `json:"previous_response,omitempty"`
		Results          []reasoningSearchCandidateInput         `json:"results"`
	}{
		Query:            r.Query,
		PreviousResponse: buildReasoningSearchPreviousResponseContext(session.RapidFollowupSeed),
		Results:          reasoningSearchCandidateInputs(candidates),
	}
	var input bytes.Buffer
	encoder := json.NewEncoder(&input)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return llm.ReasoningSearchResponse{}, nil, 0, err
	}
	systemMessage := llm.AppendReasoningSearchOutputLanguage(reasoningSearchRapidFinalizerInstruction, outputLanguageName)
	finalizerOutput := rapidFinalizerResponse{}
	promptCacheKey := llm.BuildShardedPromptCacheKey(
		fmt.Sprintf("reasoning-search-rapid-finalizer:m=%s:e=%s", stage.Model, stage.ReasoningEffort),
		session.ID,
	)
	started := time.Now()
	debug, err := service.GetStructuredOutputWithDebugInfo(
		ctx,
		llm.ReasoningSearchRapidFinalizerResponseJSONSchema,
		stage.Model,
		&stage.MaxTokens,
		[]llm.LLMBotMessage{
			{Role: "system", Content: systemMessage},
			{Role: "user", Content: strings.TrimSpace(input.String())},
		},
		&promptCacheKey,
		&stage.ReasoningEffort,
		r.Deb,
		&finalizerOutput,
	)
	summary := strings.TrimSpace(finalizerOutput.Summary)
	response := llm.ReasoningSearchResponse{
		Query:            r.Query,
		Summary:          &summary,
		ReasoningSummary: []llm.ReasoningSearchReasoningStep{},
		Results:          orderRapidFinalizerResults(candidates, finalizerOutput.OrderedUIDs),
	}
	return response, debug, time.Since(started).Milliseconds(), err
}

func orderRapidFinalizerResults(candidates []llm.ReasoningSearchResult, orderedUIDs []string) []llm.ReasoningSearchResult {
	byUID := map[string]llm.ReasoningSearchResult{}
	for _, candidate := range candidates {
		uid := strings.TrimSpace(candidate.MDBUID)
		if uid != "" {
			byUID[uid] = candidate
		}
	}

	results := make([]llm.ReasoningSearchResult, 0, len(candidates))
	seen := map[string]bool{}
	for _, rawUID := range orderedUIDs {
		uid := strings.TrimSpace(rawUID)
		if uid == "" || seen[uid] {
			continue
		}
		if candidate, ok := byUID[uid]; ok {
			results = append(results, candidate)
			seen[uid] = true
		}
	}
	for _, candidate := range candidates {
		uid := strings.TrimSpace(candidate.MDBUID)
		if uid == "" || seen[uid] {
			continue
		}
		results = append(results, candidate)
		seen[uid] = true
	}
	return results
}

func buildReasoningSearchPreviousResponseSeedAssistantContent(response *llm.ReasoningSearchResponse) string {
	if response == nil {
		return ""
	}
	summary := ""
	if response.Summary != nil {
		summary = *response.Summary
	}
	raw, err := json.Marshal(struct {
		Query   string                              `json:"query"`
		Summary string                              `json:"summary"`
		Results []reasoningSearchPreviousResultItem `json:"results"`
	}{
		Query:   response.Query,
		Summary: summary,
		Results: buildReasoningSearchPreviousResponseContext(response).Results,
	})
	if err != nil {
		return summary
	}
	return "Previous visible response. Use it as conversation context for the user's follow-up, but verify and improve with current tools/results when needed:\n" + string(raw)
}

func buildReasoningSearchDraftFollowupSeedAssistantContent(response *llm.ReasoningSearchResponse) string {
	if response == nil {
		return ""
	}
	raw, err := json.Marshal(buildReasoningSearchPreviousResponseContext(response))
	if err != nil {
		if response.Summary == nil {
			return ""
		}
		return *response.Summary
	}
	return "Previous visible response was an early draft based on partial Elasticsearch results. Use it as conversation context for the user's follow-up, but verify and improve it with tools when needed:\n" + string(raw)
}

func executeReasoningSearchInBackground(ctx context.Context, runtime *llm.Runtime, db *sql.DB, r ReasoningSearchRequest, responseSessionID string, cancellationToken uint64) {
	defer func() {
		if runtime != nil && runtime.Cancellations != nil {
			runtime.Cancellations.Delete(responseSessionID, cancellationToken)
		}
		if recovered := recover(); recovered != nil {
			log.Errorf("Reasoning Search background panic session=%s: %v\n%s", responseSessionID, recovered, debug.Stack())
			if runtime != nil && runtime.Workflow != nil {
				if finalized, err := runtime.Workflow.IsFinalizedFromDraft(responseSessionID); err == nil && finalized {
					log.Infof("Reasoning Search panic ignored because draft was already returned session=%s", responseSessionID)
					return
				}
				if err := runtime.Workflow.SetResponseSnapshot(responseSessionID, nil); err != nil && !errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
					log.Warnf("Reasoning Search failed clearing response snapshot after panic: %v", err)
				}
			}
			if runtime != nil && runtime.Progress != nil {
				runtime.Progress.Fail(responseSessionID, 0, fmt.Errorf("panic: %v", recovered))
			}
		}
	}()
	if err := executeReasoningSearchForSessionByMode(ctx, runtime, db, r, responseSessionID, true); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			log.Warnf("Reasoning Search background timed out session=%s: %v", responseSessionID, err)
			return
		}
		if isReasoningSearchCancellation(err) {
			log.Infof("Reasoning Search background canceled session=%s", responseSessionID)
			return
		}
		if runtime != nil && runtime.Workflow != nil {
			if finalized, finalErr := runtime.Workflow.IsFinalizedFromDraft(responseSessionID); finalErr == nil && finalized {
				log.Infof("Reasoning Search background error ignored because draft was already returned session=%s err=%v", responseSessionID, err)
				return
			}
		}
		log.Warnf("Reasoning Search background execution failed session=%s: %v", responseSessionID, err)
	}
}

func validateReasoningSearchResponseQuery(expected string, response *llm.ReasoningSearchResponse) error {
	expected = strings.TrimSpace(expected)
	actual := ""
	if response != nil {
		actual = strings.TrimSpace(response.Query)
	}
	if normalizeReasoningSearchQueryForComparison(expected) == normalizeReasoningSearchQueryForComparison(actual) {
		return nil
	}
	return fmt.Errorf("%w: returned query %q but expected %q", errReasoningSearchQueryMismatch, actual, expected)
}

func normalizeReasoningSearchQueryForComparison(query string) string {
	query = strings.TrimSpace(query)
	var builder strings.Builder
	lastWasSpace := false
	for _, r := range query {
		if isReasoningSearchQuoteMark(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if builder.Len() > 0 && !lastWasSpace {
				builder.WriteByte(' ')
				lastWasSpace = true
			}
			continue
		}
		builder.WriteRune(r)
		lastWasSpace = false
	}
	return strings.TrimSpace(builder.String())
}

func mergeReasoningSearchUsageBreakdown(dst **llm.ReasoningSearchUsageBreakdown, src *llm.ReasoningSearchUsageBreakdown) {
	if src == nil {
		return
	}
	if *dst == nil {
		copy := *src
		*dst = &copy
		return
	}
	(*dst).TotalTokens += src.TotalTokens
	(*dst).InputTokens += src.InputTokens
	(*dst).CachedInputTokens += src.CachedInputTokens
	(*dst).CacheWriteTokens += src.CacheWriteTokens
	(*dst).UncachedInputTokens += src.UncachedInputTokens
	(*dst).OutputTokens += src.OutputTokens
	(*dst).ReasoningTokens += src.ReasoningTokens
	(*dst).EstimatedInputCostUSD += src.EstimatedInputCostUSD
	(*dst).EstimatedCachedInputCostUSD += src.EstimatedCachedInputCostUSD
	(*dst).EstimatedCacheWriteCostUSD += src.EstimatedCacheWriteCostUSD
	(*dst).EstimatedOutputCostUSD += src.EstimatedOutputCostUSD
	(*dst).EstimatedCostUSD += src.EstimatedCostUSD
	if !src.PricingConfigured {
		(*dst).PricingConfigured = false
	}
}

func mergeReasoningSearchAttemptStats(dst *llm.ReasoningSearchResponse, src *llm.ReasoningSearchResponse) {
	if dst == nil || src == nil {
		return
	}
	dst.UsedTokens += src.UsedTokens
	dst.ReasoningIterations += src.ReasoningIterations
	if len(src.UsedTools) != 0 {
		mergedTools := make([]string, 0, len(dst.UsedTools)+len(src.UsedTools))
		seen := map[string]bool{}
		for _, tool := range dst.UsedTools {
			if !seen[tool] {
				seen[tool] = true
				mergedTools = append(mergedTools, tool)
			}
		}
		for _, tool := range src.UsedTools {
			if !seen[tool] {
				seen[tool] = true
				mergedTools = append(mergedTools, tool)
			}
		}
		dst.SetUsedTools(mergedTools)
	}
	if src.Debug == nil {
		return
	}
	if dst.Debug == nil {
		debugCopy := *src.Debug
		if src.Debug.MainModelUsage != nil {
			mainCopy := *src.Debug.MainModelUsage
			debugCopy.MainModelUsage = &mainCopy
		}
		if src.Debug.AIToolsUsage != nil {
			aiCopy := *src.Debug.AIToolsUsage
			debugCopy.AIToolsUsage = &aiCopy
		}
		if src.Debug.DraftModelUsage != nil {
			draftCopy := *src.Debug.DraftModelUsage
			debugCopy.DraftModelUsage = &draftCopy
		}
		if len(src.Debug.DraftModelRuns) != 0 {
			debugCopy.DraftModelRuns = append([]llm.ReasoningSearchUsageBreakdown(nil), src.Debug.DraftModelRuns...)
		}
		if len(src.Debug.AIToolsCalls) != 0 {
			debugCopy.AIToolsCalls = append([]llm.ReasoningSearchAIToolCallDebug(nil), src.Debug.AIToolsCalls...)
		}
		if len(src.Debug.SkippedToolCalls) != 0 {
			debugCopy.SkippedToolCalls = append([]llm.ReasoningSearchSkippedToolCallDebug(nil), src.Debug.SkippedToolCalls...)
		}
		dst.Debug = &debugCopy
		return
	}
	mergeReasoningSearchUsageBreakdown(&dst.Debug.MainModelUsage, src.Debug.MainModelUsage)
	mergeReasoningSearchUsageBreakdown(&dst.Debug.AIToolsUsage, src.Debug.AIToolsUsage)
	mergeReasoningSearchUsageBreakdown(&dst.Debug.DraftModelUsage, src.Debug.DraftModelUsage)
	dst.Debug.Add(src.Debug)
}

func mergeReasoningSearchDraftUsage(response *llm.ReasoningSearchResponse, runs []llm.ReasoningSearchUsageBreakdown, usage *llm.ReasoningSearchUsageBreakdown, deb bool) {
	if response == nil || usage == nil {
		return
	}
	response.UsedTokens += usage.TotalTokens
	if !deb && response.Debug == nil {
		return
	}
	if response.Debug == nil {
		response.Debug = &llm.ReasoningSearchDebugInfo{Enabled: true}
	}
	response.Debug.Add(&llm.ReasoningSearchDebugInfo{
		Enabled:                     true,
		PricingConfigured:           usage.PricingConfigured,
		TotalTokens:                 usage.TotalTokens,
		InputTokens:                 usage.InputTokens,
		CachedInputTokens:           usage.CachedInputTokens,
		CacheWriteTokens:            usage.CacheWriteTokens,
		UncachedInputTokens:         usage.UncachedInputTokens,
		OutputTokens:                usage.OutputTokens,
		ReasoningTokens:             usage.ReasoningTokens,
		EstimatedInputCostUSD:       usage.EstimatedInputCostUSD,
		EstimatedCachedInputCostUSD: usage.EstimatedCachedInputCostUSD,
		EstimatedCacheWriteCostUSD:  usage.EstimatedCacheWriteCostUSD,
		EstimatedOutputCostUSD:      usage.EstimatedOutputCostUSD,
		EstimatedCostUSD:            usage.EstimatedCostUSD,
		DraftModelUsage:             usage,
		DraftModelRuns:              append([]llm.ReasoningSearchUsageBreakdown(nil), runs...),
	})
}

// Runs the full reasoning workflow and stores the final per-session response
// snapshot. The shared query cache may seed an initial result, but the final
// API payload is always stored per workflow session.
func executeReasoningSearchForSessionByMode(ctx context.Context, runtime *llm.Runtime, db *sql.DB, r ReasoningSearchRequest, responseSessionID string, enableDraft bool) error {
	if runtime == nil || runtime.Workflow == nil {
		return errors.New("reasoning workflow is not initialized")
	}
	session, err := runtime.Workflow.Get(responseSessionID)
	if err != nil {
		return err
	}
	started := time.Now()
	if session.Rapid {
		err = executeRapidReasoningSearchForSession(ctx, runtime, db, r, responseSessionID)
	} else {
		err = executeReasoningSearchForSession(ctx, runtime, db, r, responseSessionID, enableDraft)
	}
	logReasoningSearchRun(runtime, r, responseSessionID, "run", started, err)
	return err
}

func executeRapidReasoningSearchForSession(ctx context.Context, runtime *llm.Runtime, db *sql.DB, r ReasoningSearchRequest, responseSessionID string) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime == nil || runtime.Tools == nil || runtime.Workflow == nil || runtime.Progress == nil || runtime.RapidConfig == nil {
		return errors.New("rapid reasoning workflow is not initialized")
	}
	if db == nil {
		return errors.New("MDB_DB is not initialized")
	}

	workflowStore := runtime.Workflow
	progressStore := runtime.Progress
	progressStatus, err := progressStore.Get(responseSessionID)
	if err != nil {
		return err
	}
	session, err := workflowStore.Get(responseSessionID)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	workflowRunRevision := session.RunRevision
	// Keep this run's revision so a later follow-up cannot be completed by it.
	progressRunRevision := progressStatus.RunRevision
	progressIteration := 0
	defer func() {
		if err == nil {
			return
		}
		if workflowStore != nil {
			if clearErr := workflowStore.SetResponseSnapshot(responseSessionID, nil, workflowRunRevision); clearErr != nil && !errors.Is(clearErr, llm.ErrReasoningSessionNotFoundOrExpired) {
				log.Warnf("Rapid Reasoning Search failed clearing response snapshot: %v", clearErr)
			}
		}
		if progressStore != nil {
			// The LLM service may have already advanced progress; preserve the latest
			// visible iteration when converting a rapid failure into terminal status.
			if status, statusErr := progressStore.Get(responseSessionID); statusErr == nil && status.Iteration > progressIteration {
				progressIteration = status.Iteration
			}
			if isReasoningSearchCancellation(err) {
				progressStore.Cancel(responseSessionID, progressIteration, progressRunRevision)
				return
			}
			progressStore.FailRun(responseSessionID, progressRunRevision, progressIteration, err)
		}
	}()

	gatherStage := session.Stages[llm.ReasoningWorkflowStageReasoning]
	initialRequestCompleted := session.InitialRequestCompleted
	outputLanguageName := reasoningSearchOutputLanguageName(r.UILanguage, r.Query)
	cacheKey := ""
	cacheEligible := false
	if runtime.ReasoningCache != nil && !r.Deb {
		cacheKey, cacheEligible = llm.ReasoningSearchCacheKeyForQuery(r.Query, true, outputLanguageName)
	}
	if cacheEligible && !initialRequestCompleted {
		if cachedEntry, ok := runtime.ReasoningCache.Get(cacheKey); ok {
			if err := storeReasoningSearchCachedResponse(runtime, db, r, responseSessionID, cachedEntry, gatherStage.MaxFollowups); err != nil {
				return err
			}
			log.Infof("Rapid Reasoning Search Cache Hit: [%s]", cacheKey)
			return nil
		}
	}

	gatherService := runtime.Services[gatherStage.Provider]
	if gatherService == nil {
		return errors.New("rapid reasoning llm service is not initialized")
	}
	systemMessage := llm.GenerateSystemMessageForRapidReasoningSearch(runtime.Tools.Tools(), gatherStage.MaxIterations, gatherStage.MaxFollowups-session.FollowupCount)
	systemMessage = llm.AppendReasoningSearchOutputLanguage(systemMessage, outputLanguageName)
	systemMessage += "\n\n" + fmt.Sprintf(reasoningSearchRapidGatherInstruction, reasoningSearchRapidSearchSize)
	messages := []llm.LLMBotMessage{{Role: "system", Content: systemMessage}}
	if session.RapidFollowupSeed != nil {
		messages = append(messages,
			llm.LLMBotMessage{Role: "user", Content: session.RapidFollowupSeed.Query},
			llm.LLMBotMessage{Role: "assistant", Content: buildReasoningSearchPreviousResponseSeedAssistantContent(session.RapidFollowupSeed)},
		)
	}
	messages = append(messages, llm.LLMBotMessage{Role: "user", Content: r.Query})

	providerID := strings.TrimSpace(gatherStage.ProviderSessionID)
	providerSessionID := &providerID
	gather := rapidGatherResponse{}
	classifierCtx, cancelClassifier := context.WithCancel(ctx)
	scheduleClassification, stopClassifier := startRapidClassificationWorker(classifierCtx, runtime, responseSessionID, r.Query, r.UILanguage, r.Deb)
	defer func() {
		cancelClassifier()
		stopClassifier()
	}()
	gatherCtx := llm.ContextWithReasoningDraftState(ctx, workflowStore, responseSessionID, scheduleClassification)
	var bootstrapDone chan error
	if handler, ok := runtime.Tools.ToolHandlers()["elasticsearch_search"]; ok {
		// Seed rapid search with one plain ES query immediately, before the gather
		// model decides its first tool call. This uses the normalized user query.
		bootstrapQuery := strings.TrimSpace(r.Query)
		if bootstrapQuery != "" {
			bootstrapArgs, marshalErr := json.Marshal(map[string]interface{}{
				"query":    bootstrapQuery,
				"language": r.UILanguage,
				"size":     reasoningSearchRapidSearchSize,
				"sort_by":  consts.SORT_BY_RELEVANCE,
			})
			if marshalErr != nil {
				return marshalErr
			}
			done, ok := llm.TrackReasoningRunWorker(gatherCtx)
			if !ok {
				return gatherCtx.Err()
			}
			bootstrapDone = make(chan error, 1)
			go func() {
				defer done()
				var bootstrapErr error
				defer func() {
					if recovered := recover(); recovered != nil {
						log.Errorf("Rapid Reasoning Search bootstrap tool panic session=%s: %v\n%s", responseSessionID, recovered, debug.Stack())
						bootstrapErr = fmt.Errorf("tool 'elasticsearch_search' execution failed: panic: %v", recovered)
					}
					bootstrapDone <- bootstrapErr
				}()
				_, bootstrapErr = handler(gatherCtx, bootstrapArgs)
			}()
		}
	}
	rapidGatherSchema := llm.ReasoningSearchRapidGatherResponseJSONSchema
	gatherPromptCacheKey := llm.BuildShardedPromptCacheKey(
		fmt.Sprintf("reasoning-search-rapid-gather:m=%s:e=%s", gatherStage.Model, gatherStage.ReasoningEffort),
		responseSessionID,
	)
	gatherStarted := time.Now()
	resolvedProviderSessionID, err := gatherService.GetReasoningStructuredOutputWithToolsForSession(
		gatherCtx,
		providerSessionID,
		&responseSessionID,
		rapidGatherSchema,
		gatherStage.Model,
		&gatherStage.MaxTokens,
		messages,
		runtime.Tools.ToolCalls(),
		runtime.Tools.ToolHandlers(),
		nil,
		nil,
		&gatherPromptCacheKey,
		&gatherStage.ReasoningEffort,
		r.Deb,
		gatherStage.MaxIterations,
		&gather,
	)
	gatherLatencyMS := time.Since(gatherStarted).Milliseconds()
	if err != nil {
		return err
	}
	if current, err := reasoningStageProviderSessionCurrent(workflowStore, responseSessionID, providerID); err != nil {
		return err
	} else if !current {
		log.Infof("Rapid Reasoning Search gather response ignored because a newer follow-up run is active session=%s", responseSessionID)
		return nil
	}
	progressIteration = gather.ReasoningIterations
	gatherStage.ProviderSessionID = resolvedProviderSessionID
	if err := workflowStore.SetStage(responseSessionID, llm.ReasoningWorkflowStageReasoning, gatherStage); err != nil {
		return err
	}
	if bootstrapDone != nil {
		bootstrapErr := <-bootstrapDone
		if bootstrapErr != nil && !isReasoningSearchCancellation(bootstrapErr) {
			log.Warnf("Rapid Reasoning Search bootstrap Elasticsearch failed session=%s: %v", responseSessionID, bootstrapErr)
		}
	}
	// Finish any active preview call before the final classification pass.
	stopClassifier()

	session, err = workflowStore.Get(responseSessionID)
	if err != nil {
		return err
	}
	candidates := rapidCollectedResults(session)
	if len(candidates) == 0 {
		if gather.NoResults {
			followupsRemaining := gatherStage.MaxFollowups - session.FollowupCount
			if followupsRemaining < 0 {
				followupsRemaining = 0
			}
			response := llm.ReasoningSearchResponse{
				Query:     r.Query,
				NoResults: true,
				Results:   []llm.ReasoningSearchResult{},
			}
			response.SetSessionID(responseSessionID)
			response.SetUsedTools(gather.UsedTools)
			response.SetReasoningSteps(gather.ReasoningSummary)
			response.SetReasoningProcessStats(gather.UsedTokens, gather.ReasoningIterations)
			response.SetFollowupBudget(gatherStage.MaxFollowups, session.FollowupCount, followupsRemaining)
			if r.Deb {
				debug := &llm.ReasoningSearchDebugInfo{
					RapidGatherModelUsage:        rapidMainModelUsage(gather.Debug),
					RapidGatherLatencyMS:         gatherLatencyMS,
					RapidGatheredCandidateCount:  0,
					RapidClassifierUnhandledUIDs: []string{},
				}
				debug.Add(gather.Debug)
				response.Debug = debug
			}
			if current, err := reasoningStageProviderSessionCurrent(workflowStore, responseSessionID, gatherStage.ProviderSessionID); err != nil {
				return err
			} else if !current {
				log.Infof("Rapid Reasoning Search no-results response ignored because a newer follow-up run is active session=%s", responseSessionID)
				return nil
			}
			if err := workflowStore.SetResponseSnapshot(responseSessionID, &response); err != nil {
				return err
			}
			if !session.InitialRequestCompleted {
				if err := workflowStore.SetFollowupState(responseSessionID, true, session.FollowupCount); err != nil {
					return err
				}
			}
			if cacheEligible && !initialRequestCompleted && runtime.ReasoningCache != nil {
				runtime.ReasoningCache.Set(cacheKey, llm.BuildReasoningSearchCacheEntryFromResponse(&response))
			}
			progressStore.CompleteRun(responseSessionID, progressRunRevision, gather.ReasoningIterations)
			return nil
		}
		return errors.New("rapid reasoning search gathered no results")
	}
	gatheredCandidateCount := len(candidates)
	followupsRemaining := gatherStage.MaxFollowups - session.FollowupCount
	if followupsRemaining < 0 {
		followupsRemaining = 0
	}
	progressStore.Finalizing(responseSessionID, gather.ReasoningIterations+1)
	progressIteration = gather.ReasoningIterations + 1
	if err := ensureRapidClassifications(ctx, runtime, responseSessionID, r.Query, r.UILanguage, r.Deb); err != nil {
		return err
	}
	session, err = workflowStore.Get(responseSessionID)
	if err != nil {
		return err
	}
	classifiedResults, err := buildRapidVisibleResults(db, r.UILanguage, session)
	if err != nil {
		return err
	}
	response := llm.ReasoningSearchResponse{
		Query:   r.Query,
		Results: classifiedResults,
	}
	finalizerDebug := (*llm.ReasoningSearchDebugInfo)(nil)
	finalizerLatencyMS := int64(0)
	if runtime.RapidConfig.FinalizerEnabled && len(classifiedResults) > 0 {
		finalizedResponse, debug, latencyMS, err := finalizeRapidReasoningSearch(ctx, runtime, session, r, outputLanguageName, classifiedResults)
		if err != nil {
			return err
		}
		finalizerDebug = debug
		finalizerLatencyMS = latencyMS
		response = finalizedResponse
		response.Query = r.Query
		mergeReasoningSearchSelectedResultMetadata(&response, classifiedResults)
	}
	response.SetSessionID(responseSessionID)
	response.SetUsedTools(gather.UsedTools)
	response.SetReasoningSteps(gather.ReasoningSummary)
	response.SetReasoningProcessStats(gather.UsedTokens, gather.ReasoningIterations)
	if finalizerDebug != nil {
		response.UsedTokens += finalizerDebug.TotalTokens
	}
	classifierUsage := aggregateReasoningSearchUsageBreakdownsForAPI(session.RapidClassifierModelRuns)
	if classifierUsage != nil {
		response.UsedTokens += classifierUsage.TotalTokens
	}
	response.SetFollowupBudget(gatherStage.MaxFollowups, session.FollowupCount, followupsRemaining)
	if r.Deb {
		debug := &llm.ReasoningSearchDebugInfo{}
		debug.RapidGatherModelUsage = rapidMainModelUsage(gather.Debug)
		debug.RapidGatherLatencyMS = gatherLatencyMS
		debug.RapidGatheredCandidateCount = gatheredCandidateCount
		debug.RapidClassifierUnhandledUIDs = []string{}
		debug.RapidClassifierResultCount = len(classifiedResults)
		debug.RapidFinalizerModelUsage = rapidMainModelUsage(finalizerDebug)
		debug.RapidFinalizerLatencyMS = finalizerLatencyMS
		debug.RapidFinalizerResultCount = len(response.Results)
		debug.Add(gather.Debug)
		if classifierUsage != nil {
			debug.Add(&llm.ReasoningSearchDebugInfo{
				PricingConfigured:           classifierUsage.PricingConfigured,
				TotalTokens:                 classifierUsage.TotalTokens,
				InputTokens:                 classifierUsage.InputTokens,
				CachedInputTokens:           classifierUsage.CachedInputTokens,
				CacheWriteTokens:            classifierUsage.CacheWriteTokens,
				UncachedInputTokens:         classifierUsage.UncachedInputTokens,
				OutputTokens:                classifierUsage.OutputTokens,
				ReasoningTokens:             classifierUsage.ReasoningTokens,
				EstimatedInputCostUSD:       classifierUsage.EstimatedInputCostUSD,
				EstimatedCachedInputCostUSD: classifierUsage.EstimatedCachedInputCostUSD,
				EstimatedCacheWriteCostUSD:  classifierUsage.EstimatedCacheWriteCostUSD,
				EstimatedOutputCostUSD:      classifierUsage.EstimatedOutputCostUSD,
				EstimatedCostUSD:            classifierUsage.EstimatedCostUSD,
				RapidClassifierModelRuns:    append([]llm.ReasoningSearchUsageBreakdown(nil), session.RapidClassifierModelRuns...),
			})
		}
		debug.Add(finalizerDebug)
		response.Debug = debug
	}
	if current, err := reasoningStageProviderSessionCurrent(workflowStore, responseSessionID, gatherStage.ProviderSessionID); err != nil {
		return err
	} else if !current {
		log.Infof("Rapid Reasoning Search final response ignored because a newer follow-up run is active session=%s", responseSessionID)
		return nil
	}
	if err := workflowStore.SetResponseSnapshot(responseSessionID, &response); err != nil {
		return err
	}
	if !session.InitialRequestCompleted {
		if err := workflowStore.SetFollowupState(responseSessionID, true, session.FollowupCount); err != nil {
			return err
		}
	}
	if cacheEligible && !initialRequestCompleted && runtime.ReasoningCache != nil {
		runtime.ReasoningCache.Set(cacheKey, llm.BuildReasoningSearchCacheEntryFromResponse(&response))
	}
	progressStore.CompleteRun(responseSessionID, progressRunRevision, gather.ReasoningIterations+1)
	return nil
}

func executeReasoningSearchForSession(ctx context.Context, runtime *llm.Runtime, db *sql.DB, r ReasoningSearchRequest, responseSessionID string, enableDraft bool) (err error) {
	const maxQueryMismatchValidationAttempts = 2

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime == nil || runtime.Tools == nil || runtime.Progress == nil || runtime.Workflow == nil {
		return errors.New("reasoning workflow is not initialized")
	}
	if db == nil {
		return errors.New("MDB_DB is not initialized")
	}

	manager := runtime.Tools
	if manager == nil {
		return errors.New("LLM_TOOLS is not initialized")
	}

	workflowStore := runtime.Workflow
	progressStore := runtime.Progress
	progressStatus, err := progressStore.Get(responseSessionID)
	if err != nil {
		return err
	}
	// Keep this run's revision so a later follow-up cannot be completed by it.
	progressRunRevision := progressStatus.RunRevision
	response := llm.ReasoningSearchResponse{}
	resolvedProviderSessionID := ""
	reasoningIterations := 0
	runProviderSessionID := ""
	defer func() {
		if err == nil {
			return
		}
		if workflowStore != nil {
			if finalized, finalErr := workflowStore.IsFinalizedFromDraft(responseSessionID); finalErr == nil && finalized {
				log.Infof("Reasoning Search background error ignored because draft was already returned session=%s err=%v", responseSessionID, err)
				return
			}
			if runProviderSessionID != "" {
				if current, currentErr := reasoningStageProviderSessionCurrent(workflowStore, responseSessionID, runProviderSessionID); currentErr == nil && !current {
					log.Infof("Reasoning Search background error ignored because a newer follow-up run is active session=%s err=%v", responseSessionID, err)
					return
				}
			}
		}
		if workflowStore != nil {
			if clearErr := workflowStore.SetResponseSnapshot(responseSessionID, nil); clearErr != nil && !errors.Is(clearErr, llm.ErrReasoningSessionNotFoundOrExpired) {
				log.Warnf("Reasoning Search failed clearing response snapshot: %v", clearErr)
			}
		}
		if progressStore != nil {
			if isReasoningSearchCancellation(err) {
				progressStore.Cancel(responseSessionID, reasoningIterations)
				return
			}
			progressStore.Fail(responseSessionID, reasoningIterations, err)
		}
	}()

	workflowSession, err := workflowStore.Get(responseSessionID)
	if err != nil {
		return err
	}
	reasoningStage, ok := workflowSession.Stages[llm.ReasoningWorkflowStageReasoning]
	if !ok || strings.TrimSpace(reasoningStage.ProviderSessionID) == "" {
		return llm.ErrReasoningSessionNotFoundOrExpired
	}
	var planningStage *llm.ReasoningWorkflowStageSession
	if stage, ok := workflowSession.Stages[llm.ReasoningWorkflowStagePlanning]; ok {
		stageCopy := stage
		planningStage = &stageCopy
	}
	var verificationStage *llm.ReasoningWorkflowStageSession
	if stage, ok := workflowSession.Stages[llm.ReasoningWorkflowStageVerification]; ok {
		stageCopy := stage
		verificationStage = &stageCopy
	}
	initialRequestCompleted := workflowSession.InitialRequestCompleted
	cachedInitialResponse := workflowSession.CachedInitialResponse
	draftFollowupSeed := workflowSession.DraftFollowupSeed
	providerID := strings.TrimSpace(reasoningStage.ProviderSessionID)
	providerSessionID := &providerID
	runProviderSessionID = providerID
	progressSessionID := responseSessionID
	followupsUsed := workflowSession.FollowupCount
	followupsRemaining := reasoningStage.MaxFollowups - followupsUsed
	if followupsRemaining < 0 {
		followupsRemaining = 0
	}

	outputLanguageName := reasoningSearchOutputLanguageName(r.UILanguage, r.Query)
	cacheKey := ""
	cacheEligible := false
	if runtime.ReasoningCache != nil && !r.Deb {
		cacheKey, cacheEligible = llm.ReasoningSearchCacheKeyForQuery(r.Query, false, outputLanguageName)
	}
	if cacheEligible && !initialRequestCompleted {
		if cachedEntry, ok := runtime.ReasoningCache.Get(cacheKey); ok {
			if err := storeReasoningSearchCachedResponse(runtime, db, r, responseSessionID, cachedEntry, reasoningStage.MaxFollowups); err != nil {
				return err
			}
			log.Infof("Reasoning Search Cache Hit: [%s]", cacheKey)
			return nil
		}
	}

	service := runtime.Services[reasoningStage.Provider]
	if service == nil {
		return errors.New("reasoning llm service is not initialized")
	}

	systemMessage := llm.GenerateSystemMessageForReasoningSearch(manager.Tools(), reasoningStage.MaxIterations, followupsRemaining)
	var planningDebug *llm.ReasoningSearchDebugInfo
	var firstIterationTools []llm.ToolCall
	var firstIterationToolHandlers map[string]llm.ToolHandler
	progressIterationOffset := 0
	if planningStage != nil && !initialRequestCompleted {
		if err := ctx.Err(); err != nil {
			return err
		}
		planningService := runtime.Services[planningStage.Provider]
		if planningService == nil {
			log.Warnf("Reasoning Search planning skipped: service for provider %q is not initialized", planningStage.Provider)
		} else {
			progressIterationOffset++
			progressStore.Planning(responseSessionID, progressIterationOffset)
			planningPromptCacheKey := llm.BuildShardedPromptCacheKey(
				fmt.Sprintf(
					"reasoning-search-planning:m=%s:e=%s",
					planningStage.Model,
					planningStage.ReasoningEffort,
				),
				responseSessionID,
			)
			planningMessages := []llm.LLMBotMessage{
				{
					Role:    "system",
					Content: llm.GenerateSystemMessageForReasoningSearchPlanning(manager.Tools()),
				},
				{
					Role:    "user",
					Content: r.Query,
				},
			}
			planningResponse := llm.ReasoningSearchPlanningResponse{}
			debugInfo, err := planningService.GetStructuredOutputWithDebugInfo(ctx,
				llm.GenerateReasoningSearchPlanningResponseJSONSchema(manager.Tools()),
				planningStage.Model,
				&planningStage.MaxTokens,
				planningMessages,
				&planningPromptCacheKey,
				&planningStage.ReasoningEffort,
				r.Deb,
				&planningResponse,
			)
			if err != nil {
				if isReasoningSearchCancellation(err) {
					return err
				}
				log.Warnf("Reasoning Search planning failed: %v", err)
			} else {
				planningDebug = debugInfo
				if r.Deb {
					planningOutput := planningResponse
					if planningResponse.FirstIterationTools != nil {
						planningOutput.FirstIterationTools = append([]llm.ReasoningSearchPlanningToolSpec(nil), planningResponse.FirstIterationTools...)
					}
					response.PlanningOutput = &planningOutput
					if debugInfo != nil {
						response.PlanningReasoningSummary = strings.TrimSpace(debugInfo.ReasoningSummary)
					}
				}
				planningText := strings.TrimSpace(planningResponse.InstructionText)
				if planningText != "" {
					systemMessage = llm.AppendReasoningSearchPlanning(systemMessage, planningText)
				}
				firstIterationTools, firstIterationToolHandlers, err = buildFirstIterationPlannedTools(manager, &planningResponse)
				if err != nil {
					log.Warnf("Reasoning Search planning tool restriction skipped: %v", err)
					firstIterationTools = nil
					firstIterationToolHandlers = nil
				}
			}
		}
	}
	progressStore.SetIterationOffset(responseSessionID, progressIterationOffset)
	systemMessage = llm.AppendReasoningSearchOutputLanguage(systemMessage, outputLanguageName)
	responseSchema, err := llm.GenerateReasoningSearchResponseJSONSchemaForLanguage(outputLanguageName)
	if err != nil {
		return err
	}
	messages := []llm.LLMBotMessage{
		{
			Role:    "system",
			Content: systemMessage,
		},
	}
	usedCachedInitialResponse := cachedInitialResponse != nil
	if cachedInitialResponse != nil {
		messages = append(messages,
			llm.LLMBotMessage{
				Role:    "user",
				Content: cachedInitialResponse.Query,
			},
			llm.LLMBotMessage{
				Role:    "assistant",
				Content: llm.BuildReasoningSearchCacheSeedAssistantContent(cachedInitialResponse),
			},
		)
	}
	if draftFollowupSeed != nil {
		messages = append(messages,
			llm.LLMBotMessage{
				Role:    "user",
				Content: draftFollowupSeed.Query,
			},
			llm.LLMBotMessage{
				Role:    "assistant",
				Content: buildReasoningSearchDraftFollowupSeedAssistantContent(draftFollowupSeed),
			},
		)
	}
	messages = append(messages, llm.LLMBotMessage{
		Role:    "user",
		Content: r.Query,
	})

	promptCacheKey := llm.BuildShardedPromptCacheKey(
		fmt.Sprintf(
			"reasoning-search:m=%s:e=%s",
			reasoningStage.Model,
			reasoningStage.ReasoningEffort,
		),
		responseSessionID,
	)

	log.Infof("Reasoning Search Query: [%s]", r.Query)
	if err := ctx.Err(); err != nil {
		return err
	}

	expectedQuery := strings.TrimSpace(r.Query)
	validateResponseQuery := !initialRequestCompleted
	currentProviderSessionID := providerSessionID
	var draftScheduler func(string)
	if enableDraft {
		draftScheduler = func(sessionID string) {
			maybeStartReasoningSearchDraft(ctx, runtime, db, r.UILanguage, sessionID, r.Deb)
		}
	}
	serviceCtx := llm.ContextWithReasoningDraftState(ctx, workflowStore, responseSessionID, draftScheduler)
	var previousReasoningAttempt *llm.ReasoningSearchResponse
	for attempt := 1; attempt <= maxQueryMismatchValidationAttempts; attempt++ {
		resolvedProviderSessionID, err = service.GetReasoningStructuredOutputWithToolsForSession(serviceCtx,
			currentProviderSessionID,
			&progressSessionID,
			responseSchema,
			reasoningStage.Model,
			&reasoningStage.MaxTokens,
			messages,
			manager.ToolCalls(),
			manager.ToolHandlers(),
			firstIterationTools,
			firstIterationToolHandlers,
			&promptCacheKey,
			&reasoningStage.ReasoningEffort,
			r.Deb,
			reasoningStage.MaxIterations,
			&response,
		)
		if err != nil {
			return err
		}
		if validateResponseQuery {
			err := validateReasoningSearchResponseQuery(expectedQuery, &response)
			if err != nil {
				if !errors.Is(err, errReasoningSearchQueryMismatch) {
					return err
				}
				if attempt == maxQueryMismatchValidationAttempts {
					return fmt.Errorf("reasoning search query mismatch after retry: %w", err)
				}
				log.Warnf("Reasoning Search query mismatch after reasoning stage: expected %q, got %q. Retrying with a fresh provider session.", expectedQuery, strings.TrimSpace(response.Query))
				previousAttempt := response
				previousReasoningAttempt = &previousAttempt
				currentProviderSessionID = nil
				continue
			}
		}
		if previousReasoningAttempt != nil {
			mergeReasoningSearchAttemptStats(&response, previousReasoningAttempt)
			response.QueryMismatchRetry = true
		}
		break
	}
	normalizeReasoningSearchNoResults(&response)
	reasoningIterations = response.ReasoningIterations
	if current, err := reasoningStageProviderSessionCurrent(workflowStore, responseSessionID, providerID); err != nil {
		return err
	} else if !current {
		log.Infof("Reasoning Search result ignored because a newer follow-up run is active session=%s", responseSessionID)
		return nil
	}
	reasoningStage.ProviderSessionID = resolvedProviderSessionID
	if err := workflowStore.SetStage(responseSessionID, llm.ReasoningWorkflowStageReasoning, reasoningStage); err != nil {
		return err
	}
	runProviderSessionID = reasoningStage.ProviderSessionID
	if usedCachedInitialResponse {
		if err := workflowStore.SetCachedInitialResponse(responseSessionID, nil); err != nil {
			return err
		}
	}
	response.SetSessionID(responseSessionID)
	currentSession, err := workflowStore.Get(responseSessionID)
	if err != nil {
		return err
	}
	response.Results, err = enrichReasoningSearchResults(db, r.UILanguage, response.Results)
	if err != nil {
		return err
	}
	populateReasoningSearchHighlightsFromEvidence(&response, currentSession.PartialResults, currentSession.PartialLookupEvidence)
	for i := range response.Results {
		response.Results[i].Origin = llm.ReasoningSearchResultOriginOriginal
	}
	if planningDebug != nil {
		response.UsedTokens += planningDebug.TotalTokens
		if response.Debug != nil {
			response.Debug.PlanningModelUsage = planningDebug.UsageBreakdown()
			response.Debug.Add(planningDebug)
		}
	}
	if finalized, err := workflowStore.IsFinalizedFromDraft(responseSessionID); err != nil {
		return err
	} else if finalized {
		log.Infof("Reasoning Search reasoning stage finished after draft was already returned session=%s; skipping verification", responseSessionID)
		progressStore.CompleteRun(responseSessionID, progressRunRevision, progressIterationOffset+response.ReasoningIterations)
		return nil
	}
	progressCompleteIteration := progressIterationOffset + response.ReasoningIterations
	if verificationStage != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if response.NoResults {
			// Verification is result-quality oriented. For an intentional
			// no-results answer, running it would usually just force needless
			// reruns of an already completed empty search.
			log.Infof("Reasoning Search verification skipped: reasoning stage intentionally returned no results")
		} else if verificationStage.MaxInputTokensForVerification > 0 && response.UsedTokens >= verificationStage.MaxInputTokensForVerification {
			log.Infof("Reasoning Search verification skipped: total tokens %d reached threshold %d", response.UsedTokens, verificationStage.MaxInputTokensForVerification)
		} else if verificationService := runtime.Services[verificationStage.Provider]; verificationService == nil {
			log.Warnf("Reasoning Search verification skipped: service for provider %q is not initialized", verificationStage.Provider)
		} else {
			progressCompleteIteration++
			progressStore.Verifying(responseSessionID, progressCompleteIteration)

			verificationPromptCacheKey := llm.BuildShardedPromptCacheKey(
				fmt.Sprintf(
					"reasoning-search-verification:m=%s:e=%s",
					verificationStage.Model,
					verificationStage.ReasoningEffort,
				),
				responseSessionID,
			)
			summary := ""
			if response.Summary != nil {
				summary = *response.Summary
			}
			verificationInput, err := json.Marshal(struct {
				Query            string                             `json:"query"`
				Summary          string                             `json:"summary"`
				ReasoningSummary []llm.ReasoningSearchReasoningStep `json:"reasoning_summary,omitempty"`
				Results          []llm.ReasoningSearchResult        `json:"results"`
			}{
				Query:            r.Query,
				Summary:          summary,
				ReasoningSummary: response.ReasoningSummary,
				Results:          response.Results,
			})
			if err != nil {
				log.Warnf("Reasoning Search verification failed to build input: %v", err)
			} else {
				verificationMessages := []llm.LLMBotMessage{
					{
						Role: "system",
						Content: fmt.Sprintf(
							llm.ReasoningSearchVerificationInstructionMask,
							fmt.Sprintf("%s\n%s", llm.GeneralReasoningSearchBaseInstruction, llm.ReasoningSearchClarificationInstruction),
						),
					},
					{
						Role:    "user",
						Content: string(verificationInput),
					},
				}
				verificationResponse := llm.ReasoningSearchVerificationResponse{}
				verificationDebug, err := verificationService.GetStructuredOutputWithDebugInfo(ctx,
					llm.GenerateReasoningSearchVerificationResponseJSONSchema(),
					verificationStage.Model,
					&verificationStage.MaxTokens,
					verificationMessages,
					&verificationPromptCacheKey,
					&verificationStage.ReasoningEffort,
					true,
					&verificationResponse,
				)
				if err != nil {
					if isReasoningSearchCancellation(err) {
						return err
					}
					log.Warnf("Reasoning Search verification failed: %v", err)
				} else {
					originalResponse := response
					if response.UsedTools != nil {
						originalResponse.UsedTools = append([]string(nil), response.UsedTools...)
					}
					if response.Results != nil {
						originalResponse.Results = append([]llm.ReasoningSearchResult(nil), response.Results...)
					}
					if response.Debug != nil {
						debugCopy := *response.Debug
						originalResponse.Debug = &debugCopy
					}

					if r.Deb {
						verificationOutput := verificationResponse
						response.VerificationOutput = &verificationOutput
					}
					initialUsedTokens := response.UsedTokens
					initialReasoningIterations := response.ReasoningIterations
					initialUsedTools := append([]string(nil), response.UsedTools...)
					var initialPlanningOutput *llm.ReasoningSearchPlanningResponse
					if response.PlanningOutput != nil {
						planningCopy := *response.PlanningOutput
						if response.PlanningOutput.FirstIterationTools != nil {
							planningCopy.FirstIterationTools = append([]llm.ReasoningSearchPlanningToolSpec(nil), response.PlanningOutput.FirstIterationTools...)
						}
						initialPlanningOutput = &planningCopy
					}
					initialPlanningReasoningSummary := response.PlanningReasoningSummary
					initialDebug := response.Debug

					if verificationResponse.NeedsAnotherIteration {
						recommendation := strings.TrimSpace(verificationResponse.Recommendation)
						if recommendation == "" {
							log.Warn("Reasoning Search verification requested another iteration without recommendation")
							if verificationDebug != nil {
								response.UsedTokens += verificationDebug.TotalTokens
								if response.Debug != nil {
									response.Debug.VerificationModel = verificationDebug.Model
									response.Debug.VerificationReasoningEffort = verificationDebug.ReasoningEffort
									response.Debug.VerificationTotalTokens = verificationDebug.TotalTokens
									response.Debug.VerificationEstimatedCostUSD = verificationDebug.EstimatedCostUSD
									response.Debug.Add(verificationDebug)
								}
							}
						} else {
							rerunMessages := []llm.LLMBotMessage{
								{
									Role:    "system",
									Content: systemMessage,
								},
								{
									Role:    "user",
									Content: "INTERNAL VERIFICATION FEEDBACK:\n" + recommendation,
								},
							}
							nextProviderSessionID := resolvedProviderSessionID
							rerunProgressOffset := progressCompleteIteration
							progressStore.SetIterationOffset(responseSessionID, rerunProgressOffset)
							rerunStage := reasoningStage
							rerunStage.MaxIterations = reasoningStage.RerunMaxIterations
							rerunResponse := llm.ReasoningSearchResponse{}
							rerunResolvedProviderSessionID := ""
							currentRerunProviderSessionID := &nextProviderSessionID
							var previousRerunAttempt *llm.ReasoningSearchResponse
							for attempt := 1; attempt <= maxQueryMismatchValidationAttempts; attempt++ {
								rerunResolvedProviderSessionID, err = service.GetReasoningStructuredOutputWithToolsForSession(ctx,
									currentRerunProviderSessionID,
									&progressSessionID,
									responseSchema,
									rerunStage.Model,
									&rerunStage.MaxTokens,
									rerunMessages,
									manager.ToolCalls(),
									manager.ToolHandlers(),
									nil,
									nil,
									&promptCacheKey,
									&rerunStage.ReasoningEffort,
									r.Deb,
									rerunStage.MaxIterations,
									&rerunResponse,
								)
								if err != nil {
									break
								}
								if validateResponseQuery {
									if err = validateReasoningSearchResponseQuery(expectedQuery, &rerunResponse); err != nil {
										if !errors.Is(err, errReasoningSearchQueryMismatch) {
											break
										}
										if attempt == maxQueryMismatchValidationAttempts {
											err = fmt.Errorf("reasoning search query mismatch after retry: %w", err)
											break
										}
										log.Warnf("Reasoning Search query mismatch after rerun stage: expected %q, got %q. Retrying with a fresh provider session.", expectedQuery, strings.TrimSpace(rerunResponse.Query))
										previousAttempt := rerunResponse
										previousRerunAttempt = &previousAttempt
										currentRerunProviderSessionID = nil
										continue
									}
								}
								if previousRerunAttempt != nil {
									mergeReasoningSearchAttemptStats(&rerunResponse, previousRerunAttempt)
									rerunResponse.QueryMismatchRetry = true
								}
								break
							}
							normalizeReasoningSearchNoResults(&rerunResponse)
							progressStore.SetIterationOffset(responseSessionID, 0)
							if err != nil {
								if isReasoningSearchCancellation(err) {
									return err
								}
								log.Warnf("Reasoning Search rerun after verification failed: %v", err)
								response = originalResponse
							} else {
								if current, currentErr := reasoningStageProviderSessionCurrent(workflowStore, responseSessionID, reasoningStage.ProviderSessionID); currentErr != nil {
									return currentErr
								} else if !current {
									log.Infof("Reasoning Search verification rerun ignored because a newer follow-up run is active session=%s", responseSessionID)
									return nil
								}
								resolvedProviderSessionID = rerunResolvedProviderSessionID
								reasoningStage.ProviderSessionID = resolvedProviderSessionID
								if err := workflowStore.SetStage(responseSessionID, llm.ReasoningWorkflowStageReasoning, reasoningStage); err != nil {
									log.Warnf("Reasoning Search failed to persist rerun session state: %v", err)
									response = originalResponse
								} else {
									runProviderSessionID = reasoningStage.ProviderSessionID
									rerunResponse.SetSessionID(responseSessionID)
									currentSession, currentErr := workflowStore.Get(responseSessionID)
									if currentErr != nil {
										return currentErr
									}
									rerunResponse.Results, err = enrichReasoningSearchResults(db, r.UILanguage, rerunResponse.Results)
									if err != nil {
										log.Warnf("Reasoning Search failed to enrich rerun results: %v", err)
										response = originalResponse
									} else {
										populateReasoningSearchHighlightsFromEvidence(&rerunResponse, currentSession.PartialResults, currentSession.PartialLookupEvidence)
										rerunResponse.QueryMismatchRetry = rerunResponse.QueryMismatchRetry || originalResponse.QueryMismatchRetry
										for i := range rerunResponse.Results {
											rerunResponse.Results[i].Origin = llm.ReasoningSearchResultOriginRerun
										}
										if len(originalResponse.Results) != 0 {
											mergedResults := make([]llm.ReasoningSearchResult, 0, len(rerunResponse.Results)+len(originalResponse.Results))
											seenResultUIDs := map[string]bool{}
											for _, result := range rerunResponse.Results {
												uid := strings.TrimSpace(result.MDBUID)
												if uid != "" {
													if seenResultUIDs[uid] {
														continue
													}
													seenResultUIDs[uid] = true
												}
												mergedResults = append(mergedResults, result)
											}
											for _, result := range originalResponse.Results {
												uid := strings.TrimSpace(result.MDBUID)
												if uid != "" {
													if seenResultUIDs[uid] {
														continue
													}
													seenResultUIDs[uid] = true
												}
												mergedResults = append(mergedResults, result)
											}
											rerunResponse.Results = mergedResults
										}
										rerunReasoningIterations := rerunResponse.ReasoningIterations
										progressCompleteIteration = rerunProgressOffset + rerunReasoningIterations
										rerunResponse.UsedTokens += initialUsedTokens
										rerunResponse.ReasoningIterations += initialReasoningIterations
										if verificationDebug != nil {
											rerunResponse.UsedTokens += verificationDebug.TotalTokens
										}
										mergedTools := make([]string, 0, len(initialUsedTools)+len(rerunResponse.UsedTools))
										seenTools := map[string]bool{}
										for _, tool := range initialUsedTools {
											if !seenTools[tool] {
												seenTools[tool] = true
												mergedTools = append(mergedTools, tool)
											}
										}
										for _, tool := range rerunResponse.UsedTools {
											if !seenTools[tool] {
												seenTools[tool] = true
												mergedTools = append(mergedTools, tool)
											}
										}
										rerunResponse.SetUsedTools(mergedTools)
										rerunResponse.PlanningOutput = initialPlanningOutput
										rerunResponse.PlanningReasoningSummary = initialPlanningReasoningSummary
										if rerunResponse.Debug != nil {
											if initialDebug != nil {
												if initialDebug.PlanningModelUsage != nil {
													planningUsageCopy := *initialDebug.PlanningModelUsage
													rerunResponse.Debug.PlanningModelUsage = &planningUsageCopy
												}
												rerunResponse.Debug.Add(initialDebug)
											}
											if verificationDebug != nil {
												rerunResponse.Debug.VerificationModel = verificationDebug.Model
												rerunResponse.Debug.VerificationReasoningEffort = verificationDebug.ReasoningEffort
												rerunResponse.Debug.VerificationTotalTokens = verificationDebug.TotalTokens
												rerunResponse.Debug.VerificationEstimatedCostUSD = verificationDebug.EstimatedCostUSD
												rerunResponse.Debug.Add(verificationDebug)
											}
										}
										if r.Deb {
											verificationOutput := verificationResponse
											rerunResponse.VerificationOutput = &verificationOutput
										}
										response = rerunResponse
									}
								}
							}
						}
					} else {
						if verificationDebug != nil {
							response.UsedTokens += verificationDebug.TotalTokens
							if response.Debug != nil {
								response.Debug.VerificationModel = verificationDebug.Model
								response.Debug.VerificationReasoningEffort = verificationDebug.ReasoningEffort
								response.Debug.VerificationTotalTokens = verificationDebug.TotalTokens
								response.Debug.VerificationEstimatedCostUSD = verificationDebug.EstimatedCostUSD
								response.Debug.Add(verificationDebug)
							}
						}
					}
				}
			}
		}
	}
	if !initialRequestCompleted {
		if err := workflowStore.SetFollowupState(responseSessionID, true, followupsUsed); err != nil {
			return err
		}
	}

	response.SetFollowupBudget(reasoningStage.MaxFollowups, followupsUsed, followupsRemaining)
	reasoningIterations = response.ReasoningIterations
	if finalized, err := workflowStore.IsFinalizedFromDraft(responseSessionID); err != nil {
		return err
	} else if finalized {
		log.Infof("Reasoning Search finished after draft was already returned session=%s; keeping draft snapshot", responseSessionID)
		progressStore.CompleteRun(responseSessionID, progressRunRevision, progressCompleteIteration)
		return nil
	}
	if current, err := reasoningStageProviderSessionCurrent(workflowStore, responseSessionID, reasoningStage.ProviderSessionID); err != nil {
		return err
	} else if !current {
		log.Infof("Reasoning Search final response ignored because a newer follow-up run is active session=%s", responseSessionID)
		return nil
	}
	if runs, usage, err := workflowStore.DraftModelUsage(responseSessionID); err != nil {
		return err
	} else {
		mergeReasoningSearchDraftUsage(&response, runs, usage, r.Deb)
	}
	if response.Debug != nil {
		// Shared ES diagnostics are rapid-only in the API response.
		response.Debug.RapidClassifierUnhandledUIDs = nil
	}
	if err := workflowStore.SetResponseSnapshot(responseSessionID, &response); err != nil {
		return err
	}
	progressStore.CompleteRun(responseSessionID, progressRunRevision, progressCompleteIteration)
	if cacheEligible && !initialRequestCompleted && runtime.ReasoningCache != nil {
		runtime.ReasoningCache.Set(cacheKey, llm.BuildReasoningSearchCacheEntryFromResponse(&response))
	}

	return nil
}

func isReasoningSearchCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func cancelReasoningSearchSession(runtime *llm.Runtime, sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if runtime == nil || runtime.Cancellations == nil || sessionID == "" {
		return false
	}
	canceled := runtime.Cancellations.Cancel(sessionID)
	if !canceled {
		return false
	}
	if runtime.Workflow != nil {
		if err := runtime.Workflow.SetResponseSnapshot(sessionID, nil); err != nil && !errors.Is(err, llm.ErrReasoningSessionNotFoundOrExpired) {
			log.Warnf("Reasoning Search failed clearing response snapshot after cancel: %v", err)
		}
	}
	if runtime.Progress != nil {
		runtime.Progress.Cancel(sessionID, 0)
	}
	return true
}

func refreshReasoningSearchSession(runtime *llm.Runtime, sessionID string) error {
	if runtime == nil || runtime.Workflow == nil {
		return errors.New("reasoning workflow is not initialized")
	}
	workflowSession, err := runtime.Workflow.Get(sessionID)
	if err != nil {
		return err
	}
	if reasoningStage, ok := workflowSession.Stages[llm.ReasoningWorkflowStageReasoning]; ok {
		refreshProviderReasoningSession(runtime, reasoningStage)
	}
	if err := runtime.Workflow.Refresh(sessionID); err != nil {
		return err
	}
	if runtime.Progress != nil {
		if err := runtime.Progress.Refresh(sessionID); err != nil && !errors.Is(err, llm.ErrReasoningProgressNotFoundOrExpired) {
			return err
		}
	}
	return nil
}

func refreshProviderReasoningSession(runtime *llm.Runtime, stage llm.ReasoningWorkflowStageSession) {
	if runtime == nil || runtime.Services == nil {
		return
	}
	providerSessionID := strings.TrimSpace(stage.ProviderSessionID)
	if providerSessionID == "" {
		return
	}
	service, ok := runtime.Services[stage.Provider].(llm.ReasoningSessionRefresher)
	if !ok || service == nil {
		return
	}
	if err := service.RefreshReasoningSession(providerSessionID); err != nil {
		log.Warnf("Reasoning Search failed refreshing provider session: provider=%q err=%v", stage.Provider, err)
	}
}

func reasoningStageProviderSessionCurrent(workflowStore *llm.ReasoningWorkflowSessionStore, sessionID string, expectedProviderSessionID string) (bool, error) {
	if workflowStore == nil {
		return false, errors.New("reasoning workflow is not initialized")
	}
	// A workflow session can outlive one provider-side reasoning session. For
	// example, a draft follow-up starts a fresh provider session while the old
	// background run may still finish later. Only the provider session currently
	// stored on the workflow is allowed to persist results or mark failures.
	workflowSession, err := workflowStore.Get(sessionID)
	if err != nil {
		return false, err
	}
	stage, ok := workflowSession.Stages[llm.ReasoningWorkflowStageReasoning]
	if !ok {
		return false, llm.ErrReasoningSessionNotFoundOrExpired
	}
	return strings.TrimSpace(stage.ProviderSessionID) == strings.TrimSpace(expectedProviderSessionID), nil
}

func buildFirstIterationPlannedTools(manager *llm.ReasoningToolManager, plan *llm.ReasoningSearchPlanningResponse) ([]llm.ToolCall, map[string]llm.ToolHandler, error) {
	if manager == nil || plan == nil || len(plan.FirstIterationTools) == 0 {
		return nil, nil, nil
	}

	definitionsByName := map[string]llm.ReasoningToolDefinition{}
	for _, definition := range manager.Definitions() {
		definitionsByName[definition.Name] = definition
	}
	baseHandlers := manager.ToolHandlers()

	plannedTools := []llm.ToolCall{}
	plannedHandlers := map[string]llm.ToolHandler{}
	nextIndex := 1

	for _, planned := range plan.FirstIterationTools {
		baseName := strings.TrimSpace(planned.ToolName)
		if baseName == "" {
			continue
		}
		definition, ok := definitionsByName[baseName]
		if !ok {
			return nil, nil, fmt.Errorf("unknown planned tool %q", baseName)
		}
		handler, ok := baseHandlers[baseName]
		if !ok {
			return nil, nil, fmt.Errorf("missing handler for planned tool %q", baseName)
		}

		baseParams, err := normalizePlannedToolParams(planned.ParamsJSON)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid params for planned tool %q: %w", baseName, err)
		}
		paramVariants := []json.RawMessage{baseParams}
		if baseName == "elasticsearch_search" {
			for _, altQuery := range planned.AlternativeQueries {
				altQuery = strings.TrimSpace(altQuery)
				if altQuery == "" {
					continue
				}
				altParams, err := withPlannedElasticsearchQuery(baseParams, altQuery)
				if err != nil {
					return nil, nil, fmt.Errorf("invalid alternative query for planned tool %q: %w", baseName, err)
				}
				paramVariants = append(paramVariants, altParams)
			}
		}

		for _, params := range paramVariants {
			plannedName := llm.MakePlannedReasoningToolName(baseName, nextIndex)
			nextIndex++
			paramsCopy := append(json.RawMessage(nil), params...)
			plannedTools = append(plannedTools, llm.ToolCall{
				Type: "function",
				Function: map[string]interface{}{
					"name":        plannedName,
					"description": buildPlannedToolDescription(definition.Description, paramsCopy),
					"parameters": map[string]interface{}{
						"type":                 "object",
						"properties":           map[string]interface{}{},
						"additionalProperties": false,
					},
				},
			})
			plannedHandlers[plannedName] = func(baseHandler llm.ToolHandler, fixedArgs json.RawMessage) llm.ToolHandler {
				return func(ctx context.Context, _ json.RawMessage) (string, error) {
					return baseHandler(ctx, fixedArgs)
				}
			}(handler, paramsCopy)
		}
	}

	if len(plannedTools) == 0 {
		return nil, nil, nil
	}
	return plannedTools, plannedHandlers, nil
}

func normalizePlannedToolParams(raw string) (json.RawMessage, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid([]byte(raw)) {
		return nil, fmt.Errorf("params must be valid JSON")
	}
	if raw == "null" {
		return json.RawMessage("{}"), nil
	}
	if !strings.HasPrefix(raw, "{") {
		return nil, fmt.Errorf("params must be a JSON object")
	}
	return append(json.RawMessage(nil), raw...), nil
}

func withPlannedElasticsearchQuery(raw json.RawMessage, query string) (json.RawMessage, error) {
	params := map[string]interface{}{}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	params["query"] = query
	updated, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func buildPlannedToolDescription(baseDescription string, params json.RawMessage) string {
	baseDescription = strings.TrimSpace(baseDescription)
	if baseDescription == "" {
		baseDescription = "Run the planned first-step tool with fixed arguments."
	}
	return fmt.Sprintf("%s Predefined fixed arguments: %s", baseDescription, strings.TrimSpace(string(params)))
}

func reasoningSearchOutputLanguageName(uiLanguage string, query string) string {
	languageCode := strings.TrimSpace(uiLanguage)
	if languageCode == "" {
		order := utils.DetectLanguage(query, consts.DEFAULT_UI_LANGUAGE, "", nil)
		if len(order) > 0 {
			languageCode = order[0]
		}
	}

	if tag, ok := utils.MDB_TO_GO[languageCode]; ok {
		return display.English.Tags().Name(tag)
	}
	return display.English.Tags().Name(utils.MDB_TO_GO[consts.DEFAULT_UI_LANGUAGE])
}

func rewriteReasoningSearchQuery(query string) string {
	runes := []rune(query)
	if len(runes) == 0 {
		return query
	}

	var builder strings.Builder
	for i, r := range runes {
		builder.WriteRune(r)
		if !isReasoningSearchRewriteLetter(r) {
			continue
		}
		if i > 0 && isReasoningSearchQueryWordRune(runes[i-1]) {
			continue
		}
		if i+1 < len(runes) && (isReasoningSearchQueryWordRune(runes[i+1]) || isReasoningSearchGeresh(runes[i+1])) {
			continue
		}
		builder.WriteByte('\'')
	}
	return builder.String()
}

func isReasoningSearchRewriteLetter(r rune) bool {
	return r >= 'א' && r <= 'י'
}

func isReasoningSearchQueryWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isReasoningSearchGeresh(r rune) bool {
	return r == '\'' || r == '׳'
}

func isReasoningSearchQuoteMark(r rune) bool {
	return r == '\'' || r == '"' || r == '׳' || r == '״'
}
