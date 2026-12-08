package adtclient

import (
	"context"
	"fmt"
	"net/http"

	"github.com/Hochfrequenz/adtler/adt"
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

// probeQuery is the readiness probe's ADT call: one row of E070 through
// ADT's data preview. It is the same kind of call the transport list makes
// (SQLTransportLister; the review preflight's E071 fallback too), so it needs
// no authorization the service does not already need, and "ready" means the
// service's own calls work.
const probeQuery = "SELECT TRKORR FROM E070"

// adtProbe returns the readiness probe: probeQuery through the adtler client.
//
// The probe deliberately goes through adtler rather than a separate
// http.Client, so that it sends exactly what real traffic sends: adtler puts
// the Basic credentials on every request, together with the SAP session
// cookie from its jar and its cached CSRF token. SAP is expected to
// authenticate a request that carries a live security-session cookie by the
// session rather than by the password (not measured here). A separate,
// cookie-less probe would then log on differently from real traffic while
// both share one breaker: a session-borne call could close a breaker the
// probe had opened, the next probe would reopen it, and each cycle would cost
// a failed logon the latch never counts. It would also open a new SAP
// security session on every probe. Through adtler, the probe and real traffic
// are the same kind of request, and the breaker judges one thing.
func adtProbe(client adt.Client) func(context.Context) error {
	return func(ctx context.Context) error {
		if _, err := client.RunQuery(ctx, probeQuery, 1); err != nil {
			return fmt.Errorf("readiness probe: %w", err)
		}
		return nil
	}
}
