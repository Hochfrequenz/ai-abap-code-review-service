package aireview

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/Hochfrequenz/adtler/adt"
	"github.com/gin-gonic/gin"
	"github.com/hochfrequenz/btpingo"
	"github.com/hochfrequenz/btpingo/ginpingo"

	"github.com/hochfrequenz/ai-abap-code-review-service/internal/agent"
	"github.com/hochfrequenz/ai-abap-code-review-service/internal/reviewstore"
	"github.com/hochfrequenz/ai-abap-code-review-service/internal/ui"
)

// ReviewRunner is the single point of coupling between the HTTP handler and the
// AI backend. Swap the implementation in cmd/server/main.go to replace Claude
// with a different AI provider (e.g. OpenAI, Gemini) without touching the
// handler or any other layer.
// model must be a non-empty key from agent.AllowedModels(); promptKey must be a non-empty
// key from agent.AllowedPrompts(). Empty string is rejected with 400. userComment is
// optional free text; pass "" when absent.
type ReviewRunner interface {
	// Preflight checks the transport request before any AI tokens are spent.
	// Returns a German user-facing error if the TR is unreachable or has no reviewable objects.
	Preflight(ctx context.Context, trID string) error
	Run(ctx context.Context, trID, model, promptKey, userComment string) (string, reviewstore.TokenUsage, error)
}

// TransportRequestLister retrieves open CTS transport requests from SAP ADT.
// Satisfied by adtler.Client in production; use a one-method fake in tests.
type TransportRequestLister interface {
	GetTransportRequests(ctx context.Context, user, status string) ([]adt.TransportRequest, error)
}

type reviewRequest struct {
	// TransportRequestID is a SAP CTS transport request number.
	// Format: 3-character system ID + K + 6 digits, all uppercase — e.g. NPLK900014.
	// The binding tag is a cheap first gate; agent.ValidTRNumber enforces the format.
	// form tag covers HTMX's default application/x-www-form-urlencoded submissions;
	// json tag covers direct API calls with Content-Type: application/json.
	TransportRequestID string `json:"transport_request_id" form:"transport_request_id" binding:"required,uppercase,min=9,max=10"`
	// Model is a Claude model ID from agent.AllowedModels().
	// The form <select> always submits a value; direct API calls must supply one.
	Model string `json:"model" form:"model"`
	// Prompt is the review style key from agent.AllowedPrompts().
	Prompt string `json:"prompt" form:"prompt"`
	// TRTitle and TRAuthor are display-only transport-request metadata, looked up
	// client-side from the loaded TR list and submitted alongside the form. Both
	// are optional (empty when the typed TR number is not in the browser's list)
	// and are never used for logic — only rendered as escaped text in the review
	// header. No binding constraints: untrusted, cosmetic.
	TRTitle  string `json:"tr_title" form:"tr_title"`
	TRAuthor string `json:"tr_author" form:"tr_author"`
	// UserComment is optional free text the submitter typed — e.g. acceptance
	// criteria the review should check the code against. It is rendered
	// (escaped) in the review header and also passed to the LLM as review
	// context, never as system-prompt instructions — see agent.Runner.Run.
	// Capped so an accidental large paste can't balloon token cost.
	UserComment string `json:"user_comment" form:"user_comment" binding:"max=2000"`
}

const contentTypeHTML = "text/html; charset=utf-8"

// Register attaches the aireview routes to the JWT-guarded api group.
// rootCtx must be the server's root context (not a request context) so the
// goroutine continues after the HTTP response is written.
func Register(api *gin.RouterGroup, rootCtx context.Context, store reviewstore.JobStore, runner ReviewRunner, lister TransportRequestLister, tmpl ui.Templates) {
	api.POST("/reviews", postReview(rootCtx, store, runner, tmpl))
	api.GET("/reviews/:id/status", getStatus(store, tmpl))
	api.GET("/transport-requests", getTransportRequests(lister))
}

func postReview(rootCtx context.Context, store reviewstore.JobStore, runner ReviewRunner, _ ui.Templates) gin.HandlerFunc {
	return func(c *gin.Context) {
		// tmpl is unused: POST response is a hardcoded HTML bootstrap fragment
		var req reviewRequest
		// ShouldBind auto-detects content type: handles both form-encoded (HTMX default)
		// and JSON (direct API calls).
		if err := c.ShouldBind(&req); err != nil {
			ginpingo.AbortError(c, http.StatusBadRequest, btpingo.CodeInvalidRequest, "transport_request_id is required", nil)
			return
		}

		if !agent.ValidTRNumber(req.TransportRequestID) {
			ginpingo.AbortError(c, http.StatusBadRequest, btpingo.CodeInvalidRequest,
				"Transportauftragsnummer ungültig — erwartet z. B. S4UK900123", nil)
			return
		}

		// Prompt is required — must be a key from agent.AllowedPrompts().
		// No silent defaulting: the form always submits a value via the <select>.
		if _, ok := agent.AllowedPrompts()[req.Prompt]; !ok {
			ginpingo.AbortError(c, http.StatusBadRequest, btpingo.CodeInvalidRequest,
				fmt.Sprintf("Rezensions-Stil unbekannt %q — erlaubt: %s", req.Prompt, allowedPromptKeys()), nil)
			return
		}
		// Model is required — must be a key from agent.AllowedModels().
		// No silent defaulting: the form always submits a value via the <select>.
		if _, ok := agent.AllowedModels()[req.Model]; !ok {
			ginpingo.AbortError(c, http.StatusBadRequest, btpingo.CodeInvalidRequest,
				fmt.Sprintf("Modell fehlt oder unbekannt %q — erlaubt: %s", req.Model, allowedModelKeys()), nil)
			return
		}

		// Leading/trailing whitespace is not meaningful content — trimming here
		// means a whitespace-only comment is treated as absent everywhere
		// downstream (no empty <user_comment> block, no empty header line).
		userComment := strings.TrimSpace(req.UserComment)

		// Model/Prompt keys are validated above, so the lookups always hit.
		// AllowedModels labels carry HTML entities for the <option> context
		// (e.g. "&gt;1€"); decode to plain text here so html/template re-escapes
		// them correctly when rendering the review header.
		job, err := store.Create(c.Request.Context(), reviewstore.JobMeta{
			TRID:        req.TransportRequestID,
			TRTitle:     req.TRTitle,
			TRAuthor:    req.TRAuthor,
			ModelLabel:  html.UnescapeString(agent.AllowedModels()[req.Model]),
			PromptLabel: agent.AllowedPrompts()[req.Prompt].Label,
			UserComment: userComment,
		})
		if err != nil {
			ginpingo.AbortError(c, http.StatusInternalServerError, btpingo.CodeInternal, "failed to create review job", err)
			return
		}

		// Use context.WithoutCancel so the goroutine outlives the HTTP response.
		go func(ctx context.Context, jobID, trID, model, promptKey, userComment string) {
			_ = store.MarkRunning(ctx, jobID)
			if err := runner.Preflight(ctx, trID); err != nil {
				// The goroutine is the error boundary for the job: log the full
				// cause chain once here; the stored message is user-facing only.
				slog.ErrorContext(ctx, "review job failed", "stage", "preflight", "job_id", jobID, "tr", trID, "err", err, "cause", preflightCause(err))
				_ = store.MarkFailed(ctx, jobID, err.Error())
				return
			}
			md, usage, runErr := runner.Run(ctx, trID, model, promptKey, userComment)
			if runErr != nil {
				slog.ErrorContext(ctx, "review job failed", "stage", "run", "job_id", jobID, "tr", trID, "model", model, "err", runErr)
				_ = store.MarkFailed(ctx, jobID, runErr.Error())
				return
			}
			_ = store.MarkDone(ctx, jobID, md, usage)
		}(context.WithoutCancel(rootCtx), job.ID, job.TRID, req.Model, req.Prompt, userComment)

		fragment := fmt.Sprintf(
			`<p>Review gestartet — <a href="/reviews/%s">Ergebnisse anzeigen</a></p>`+
				`<div hx-get="/api/reviews/%s/status" hx-trigger="every 3s" hx-swap="outerHTML">⏳ Wird gestartet…</div>`,
			job.ID, job.ID,
		)
		c.Data(http.StatusOK, contentTypeHTML, []byte(fragment))
	}
}

func getStatus(store reviewstore.JobStore, tmpl ui.Templates) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		job, err := store.Get(c.Request.Context(), id)
		if err != nil {
			// store.Get returns an error only when the id is not found — the in-memory
			// store never fails for any other reason. A persistent store implementation
			// should map "not found" to a sentinel error and propagate other errors as
			// CodeInternal.
			ginpingo.AbortError(c, http.StatusNotFound, btpingo.CodeNotFound, "review not found", err)
			return
		}

		html, err := tmpl.RenderStatus(job)
		if err != nil {
			ginpingo.AbortError(c, http.StatusInternalServerError, btpingo.CodeInternal, "render failed", err)
			return
		}
		c.Data(http.StatusOK, contentTypeHTML, []byte(html))
	}
}

// openTR is the JSON representation of a transport request sent to the browser.
// The browser-side JS filters these client-side by number, owner, and description.
type openTR struct {
	Number      string `json:"number"`
	Owner       string `json:"owner"`
	Description string `json:"description"`
}

// getTransportRequests returns transport requests as a JSON array, sorted by
// number descending (newest first). Accepts ?released=true to drop the TRSTATUS
// filter entirely (returns all statuses: open, released, locked). The browser
// fetches this once on page load and filters client-side. On ADT error returns
// an empty JSON array.
func getTransportRequests(lister TransportRequestLister) gin.HandlerFunc {
	return func(c *gin.Context) {
		if lister == nil {
			c.JSON(http.StatusOK, []openTR{})
			return
		}
		status := "D"
		if c.Query("released") == "true" {
			status = "" // empty = all statuses
		}
		trs, err := lister.GetTransportRequests(c.Request.Context(), "", status)
		if err != nil {
			slog.InfoContext(c.Request.Context(), "transport-requests fetch failed", "err", err)
			c.JSON(http.StatusOK, []openTR{})
			return
		}
		sort.SliceStable(trs, func(i, j int) bool { return trs[i].Number > trs[j].Number })
		result := make([]openTR, 0, len(trs))
		for _, tr := range trs {
			result = append(result, openTR{
				Number:      tr.Number,
				Owner:       tr.Owner,
				Description: tr.Description,
			})
		}
		c.JSON(http.StatusOK, result)
	}
}

func allowedModelKeys() string {
	keys := make([]string, 0, len(agent.AllowedModels()))
	for k := range agent.AllowedModels() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

func allowedPromptKeys() string {
	keys := make([]string, 0, len(agent.AllowedPrompts()))
	for k := range agent.AllowedPrompts() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

// preflightCause returns the technical cause wrapped in an *agent.UserError,
// or err itself when it carries no separate cause.
func preflightCause(err error) error {
	var ue *agent.UserError
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err
	}
	return err
}
