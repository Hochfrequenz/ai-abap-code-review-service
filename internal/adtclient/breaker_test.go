package adtclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sapmcpconfig "github.com/Hochfrequenz/sap-mcp-config/v2"
	"github.com/hochfrequenz/btpingo"
)

// sapStub counts every request that reaches "SAP". Under Basic auth each of
// them is a logon attempt, so the count is what these tests are about.
type sapStub struct {
	*httptest.Server
	requests atomic.Int32
	last     atomic.Pointer[http.Request]
}

func newSAPStub(t *testing.T, handler http.HandlerFunc) *sapStub {
	t.Helper()
	s := &sapStub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		s.last.Store(r.Clone(context.Background()))
		handler(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// rejectLogon answers like SAP does for a wrong password or a locked user: a
// 401 with a Basic challenge.
func rejectLogon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("WWW-Authenticate", `Basic realm="SAP NetWeaver Application Server [ABC/100]"`)
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte("<html><body>Logon failed</body></html>"))
}

func stubSAP(t *testing.T, s *sapStub) *SAP {
	t.Helper()
	cfg := sapmcpconfig.SAPSystem{Host: s.URL, User: "TECHUSER", Password: "secret", Client: "100"}
	return newSAP(cfg, http.DefaultTransport, btpingo.NewLogonBreaker())
}

func Test_WrongPassword_ReachesSAPOnce_AcrossClientAndProbe(t *testing.T) {
	s := newSAPStub(t, rejectLogon)
	sap := stubSAP(t, s)
	ctx := context.Background()

	// The first call is the breaker's verifier and gets SAP's 401.
	if _, err := sap.Client.RunQuery(ctx, "SELECT TRKORR FROM E070", 1); err == nil {
		t.Fatal("first RunQuery: want an error for a rejected logon")
	}
	// Everything after it - further ADT calls of a review, the transport
	// list, readiness probes - must be refused without reaching SAP.
	for i := 0; i < 5; i++ {
		_, err := sap.Client.RunQuery(ctx, "SELECT TRKORR FROM E070", 1)
		if !errors.Is(err, btpingo.ErrLogonRejected) {
			t.Fatalf("RunQuery #%d: err = %v, want ErrLogonRejected", i+2, err)
		}
		if err := sap.Probe(ctx); !errors.Is(err, btpingo.ErrLogonRejected) {
			t.Fatalf("Probe #%d: err = %v, want ErrLogonRejected", i+1, err)
		}
	}
	if got := s.requests.Load(); got != 1 {
		t.Fatalf("SAP saw %d logon attempts, want 1", got)
	}
	if err := sap.Breaker.Gate(); err == nil {
		t.Fatal("Gate: want an error while the breaker is open")
	}
}

func Test_Readiness_WithBreakerGate_DoesNotProbeAfterRejection(t *testing.T) {
	s := newSAPStub(t, rejectLogon)
	sap := stubSAP(t, s)
	ready := btpingo.NewReadiness(sap.Probe, btpingo.WithReadinessGate(sap.Breaker.Gate))

	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		ready.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("/readyz #%d: status = %d, want 503", i+1, w.Code)
		}
	}
	if got := s.requests.Load(); got != 1 {
		t.Fatalf("SAP saw %d logon attempts, want 1", got)
	}
}

func Test_Probe_SendsCredentialsClientAndAccept(t *testing.T) {
	s := newSAPStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	sap := stubSAP(t, s)

	if err := sap.Probe(context.Background()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	r := s.last.Load()
	if r.Method != http.MethodGet || r.URL.Path != probePath {
		t.Fatalf("probe sent %s %s, want GET %s", r.Method, r.URL.Path, probePath)
	}
	if u, p, ok := r.BasicAuth(); !ok || u != "TECHUSER" || p != "secret" {
		t.Fatalf("probe Basic auth = %q/%q (ok=%v), want the destination's user", u, p, ok)
	}
	if got := r.Header.Get("sap-client"); got != "100" {
		t.Fatalf("sap-client = %q, want 100", got)
	}
	if got := r.Header.Get("Accept"); !strings.Contains(got, "application/atomsvc+xml") {
		t.Fatalf("Accept = %q, want the discovery media type", got)
	}
}

func Test_Probe_Non2xxIsNotReady(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusForbidden, http.StatusInternalServerError} {
		s := newSAPStub(t, func(w http.ResponseWriter, _ *http.Request) {
			if status == http.StatusFound {
				w.Header().Set("Location", "/sap/public/bc/icf/logon")
			}
			w.WriteHeader(status)
		})
		sap := stubSAP(t, s)
		if err := sap.Probe(context.Background()); err == nil {
			t.Fatalf("status %d: Probe returned nil, want an error", status)
		}
		if got := s.requests.Load(); got != 1 {
			t.Fatalf("status %d: SAP saw %d requests, want 1 (redirects are not followed)", status, got)
		}
	}
}

func Test_AcceptedLogon_ClosesBreaker(t *testing.T) {
	s := newSAPStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	sap := stubSAP(t, s)
	if err := sap.Probe(context.Background()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if got := sap.Breaker.State(destinationName); got != btpingo.BreakerClosed {
		t.Fatalf("breaker state = %v, want closed after a 2xx", got)
	}
}

// trackedBody records whether RoundTrip closed it.
type trackedBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackedBody) Close() error { b.closed.Store(true); return nil }

func Test_breakerTransport_RefusedRequestClosesBody(t *testing.T) {
	s := newSAPStub(t, rejectLogon)
	rt := &breakerTransport{breaker: btpingo.NewLogonBreaker(), destName: destinationName, next: http.DefaultTransport}

	first, err := http.NewRequest(http.MethodGet, s.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(first)
	if err != nil {
		t.Fatalf("first RoundTrip: %v", err)
	}
	_ = resp.Body.Close()

	body := &trackedBody{Reader: strings.NewReader("<xml/>")}
	req, err := http.NewRequest(http.MethodPost, s.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RoundTrip(req); !errors.Is(err, btpingo.ErrLogonRejected) {
		t.Fatalf("second RoundTrip: err = %v, want ErrLogonRejected", err)
	}
	if !body.closed.Load() {
		t.Fatal("refused request: body not closed")
	}
	if got := s.requests.Load(); got != 1 {
		t.Fatalf("SAP saw %d requests, want 1", got)
	}
}
