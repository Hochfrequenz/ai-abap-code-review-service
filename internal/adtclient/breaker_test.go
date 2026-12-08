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

func Test_Readiness_WrongPassword_DoesNotProbeAgain(t *testing.T) {
	s := newSAPStub(t, rejectLogon)
	ready := stubSAP(t, s).Readiness()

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

// Test_Readiness_GateDropsCachedReady pins the gate: a "ready" cached from
// before must not be served once a review call has opened the breaker. The
// cache alone (30 s TTL) would keep answering 200.
func Test_Readiness_GateDropsCachedReady(t *testing.T) {
	var reject atomic.Bool
	ok := workingSAP(0)
	s := newSAPStub(t, func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() {
			rejectLogon(w, r)
			return
		}
		ok(w, r)
	})
	sap := stubSAP(t, s)
	ready := sap.Readiness()

	w := httptest.NewRecorder()
	ready.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/readyz before rejection: status = %d, want 200", w.Code)
	}

	reject.Store(true)
	if _, err := sap.Client.RunQuery(context.Background(), probeQuery, 1); err == nil {
		t.Fatal("RunQuery after the password went bad: want an error")
	}
	before := s.requests.Load()

	w = httptest.NewRecorder()
	ready.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz after rejection: status = %d, want 503 (cached ready must be dropped)", w.Code)
	}
	if got := s.requests.Load(); got != before {
		t.Fatalf("/readyz reached SAP %d more times while the breaker was open, want 0", got-before)
	}
}

// workingSAP answers like an ADT node with a valid technical user: the CSRF
// preflight gets a token and a session cookie, the data preview one row.
// dataPreviewStatus, if set, replaces the data preview's answer.
func workingSAP(dataPreviewStatus int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sap/bc/adt/discovery":
			w.Header().Set("X-CSRF-Token", "token")
			http.SetCookie(w, &http.Cookie{Name: "SAP_SESSIONID_ABC_100", Value: "session", Path: "/"})
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/sap/bc/adt/datapreview/freestyle":
			if dataPreviewStatus != 0 {
				w.WriteHeader(dataPreviewStatus)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<dataPreview:tableData xmlns:dataPreview="http://www.sap.com/adt/dataPreview">
  <dataPreview:totalRows>1</dataPreview:totalRows>
  <dataPreview:columns><dataPreview:metadata dataPreview:name="TRKORR" dataPreview:type="C"/>
  <dataPreview:dataSet><dataPreview:data>ABCK900001</dataPreview:data></dataPreview:dataSet></dataPreview:columns>
</dataPreview:tableData>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func Test_Probe_RunsTheQueryThroughAdtlersSession(t *testing.T) {
	s := newSAPStub(t, workingSAP(0))
	sap := stubSAP(t, s)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if err := sap.Probe(ctx); err != nil {
			t.Fatalf("Probe #%d: %v", i+1, err)
		}
	}
	r := s.last.Load()
	if r.Method != http.MethodPost || r.URL.Path != "/sap/bc/adt/datapreview/freestyle" {
		t.Fatalf("probe sent %s %s, want the data preview POST", r.Method, r.URL.Path)
	}
	if got := r.Header.Get("sap-client"); got != "100" {
		t.Fatalf("sap-client = %q, want 100", got)
	}
	// The probe must ride adtler's SAP session like real traffic does, so
	// that it and the real calls are judged by the breaker on the same logon.
	if c, err := r.Cookie("SAP_SESSIONID_ABC_100"); err != nil || c.Value != "session" {
		t.Fatalf("probe did not send adtler's session cookie (err=%v)", err)
	}
	// One CSRF preflight for the session, then one query per probe.
	if got := s.requests.Load(); got != 3 {
		t.Fatalf("SAP saw %d requests, want 3", got)
	}
	if got := sap.Breaker.State(destinationName); got != btpingo.BreakerClosed {
		t.Fatalf("breaker state = %v, want closed after accepted calls", got)
	}
}

func Test_Probe_Non2xxIsNotReady(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		s := newSAPStub(t, workingSAP(status))
		sap := stubSAP(t, s)
		if err := sap.Probe(context.Background()); err == nil {
			t.Fatalf("data preview status %d: Probe returned nil, want an error", status)
		}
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
