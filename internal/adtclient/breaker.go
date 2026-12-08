package adtclient

import (
	"context"
	"fmt"
	"net/http"

	sapmcpconfig "github.com/Hochfrequenz/sap-mcp-config/v2"
	"github.com/hochfrequenz/btpingo"
)

// breakerTransport sends every request of the adtler client through a
// btpingo.LogonBreaker.
//
// Why: the destination authenticates the SAP technical user with Basic auth,
// and SAP counts every rejected Basic logon towards login/fails_to_user_lock
// (default 5). adtler itself no longer replays a 401 (adtler#222), but every
// further ADT call - the next tool call of a running review, the next review,
// the transport list on every page load, a /readyz probe - would send the
// rejected password again, and a handful of those lock the user. The
// destination is read once at startup, so a wrong password stays wrong until
// the app is restarted; the breaker stops sending it after the first
// rejection. See btpingo.LogonBreaker for the states and the bounds.
//
// The breaker is applied at the transport rather than with
// btpingo.WithLogonBreaker or LogonBreaker.Wrap because this service has no
// btpingo.Service: adtler makes the HTTP calls and only takes a RoundTripper.
// At this level each HTTP attempt is judged on its own, adtler's CSRF
// preflight included, which is the granularity the breaker counts in.
type breakerTransport struct {
	breaker  *btpingo.LogonBreaker
	destName string
	next     http.RoundTripper
}

// RoundTrip implements http.RoundTripper. A call the breaker refuses comes
// back as btpingo.ErrLogonRejected or btpingo.ErrLogonUnverified, wrapped by
// net/http in a *url.Error; errors.Is still finds it.
func (t *breakerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	called := false
	resp, err := t.breaker.Guard(req.Context(), t.destName, func(ctx context.Context) (*http.Response, error) {
		called = true
		// ctx is the request's own context, or for the breaker's single
		// verifier/probe call a copy detached from the caller's cancellation.
		return t.next.RoundTrip(req.WithContext(ctx))
	})
	if !called && req.Body != nil {
		// RoundTrip must close the request body even when it fails; next
		// never saw this request, so nobody else will.
		_ = req.Body.Close()
	}
	return resp, err
}

// probePath is the ADT discovery document: the same ICF node and the same
// request adtler's CSRF preflight sends first, so the probe tests exactly the
// logon every review depends on.
const probePath = "/sap/bc/adt/discovery"

// discoveryProbe returns the readiness probe: one GET on the discovery
// document with the destination's Basic credentials, through rt (the
// breaker-guarded transport). It does not use adtler's client because that
// client keeps a session cookie and fetches discovery only once; the probe
// must send the credentials and reach SAP every time it runs.
//
// Redirects are not followed: a 3xx (for example to a logon page) is not a
// working ADT node. The body is not read; only the status matters.
func discoveryProbe(cfg sapmcpconfig.SAPSystem, rt http.RoundTripper) func(context.Context) error {
	hc := &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Host+probePath, nil)
		if err != nil {
			return fmt.Errorf("readiness probe: %w", err)
		}
		req.SetBasicAuth(cfg.User, cfg.Password)
		if cfg.Client != "" {
			req.Header.Set("sap-client", cfg.Client)
		}
		// S/4 answers this GET with 400 when no Accept is sent; same value
		// as adtler's preflight.
		req.Header.Set("Accept", "application/atomsvc+xml, */*")
		resp, err := hc.Do(req)
		if err != nil {
			return fmt.Errorf("readiness probe: %w", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("readiness probe: %s answered HTTP %d", probePath, resp.StatusCode)
		}
		return nil
	}
}
