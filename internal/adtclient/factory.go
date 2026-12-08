// internal/adtclient/factory.go
package adtclient

import (
	"context"
	"fmt"
	"net/http"

	"github.com/Hochfrequenz/adtler/adt"
	sapmcpconfig "github.com/Hochfrequenz/sap-mcp-config/v2"
	"github.com/hochfrequenz/btpingo"
)

// destinationName is the BTP Destination configured for the on-premise SAP system.
// Update this value in config.yml under examples.destination_name; apply-config
// rewrites this constant automatically.
const (
	destinationName = "HF_S4"
	// sapClientNumber is the three-digit SAP client number (e.g. "100").
	// Update via config.yml examples.sap_client; apply-config rewrites this constant.
	sapClientNumber = "100"
)

// SAP is the on-premise connection NewFromBTPEnv builds: the adtler client,
// the logon breaker every one of its requests goes through, and a readiness
// probe that goes through the same breaker.
type SAP struct {
	// Client is the adtler client. Every HTTP request it sends, the CSRF
	// preflight included, passes Breaker first.
	Client adt.Client
	// Breaker guards the technical user of the destination against an SAP
	// user lock. Its Gate method is the readiness gate.
	Breaker *btpingo.LogonBreaker
	// Probe is the readiness probe for btpingo.NewReadiness: one ADT data
	// preview query through Client, and so through Breaker.
	Probe func(ctx context.Context) error
}

// NewFromBTPEnv builds an adtler Client that routes through the BTP
// Connectivity service's SOCKS5 proxy to the on-premise SAP system.
// This is the single place in the service that bridges btpingo and adtler.
func NewFromBTPEnv(ctx context.Context, env btpingo.Env) (*SAP, error) {
	// NewTokenFetcher takes an optional *http.Client (nil = 10s default).
	// Fetch takes (ctx, tokenBaseURL, clientID, clientSecret); env.Dest.URL
	// is the XSUAA token base URL from the destination service binding.
	fetcher := btpingo.NewTokenFetcher(nil)

	destToken, err := fetcher.Fetch(ctx, env.Dest.URL, env.Dest.ClientID, env.Dest.ClientSecret)
	if err != nil {
		return nil, fmt.Errorf("destination token: %w", err)
	}

	// LookupDestination takes (ctx, httpClient, cred, bearer, name).
	// Passing nil for httpClient uses a 10s default.
	dest, err := btpingo.LookupDestination(ctx, nil, env.Dest, destToken, destinationName)
	if err != nil {
		return nil, fmt.Errorf("lookup destination %q: %w", destinationName, err)
	}

	// ConnTokenProvider takes *http.Request so cancellation propagates
	// into the token fetch.
	provider := btpingo.ConnTokenProvider(func(req *http.Request) (string, error) {
		return fetcher.Fetch(req.Context(), env.Conn.URL, env.Conn.ClientID, env.Conn.ClientSecret)
	})

	transport, err := btpingo.NewOnPremiseTransport(env.Conn, provider)
	if err != nil {
		return nil, fmt.Errorf("on-premise transport: %w", err)
	}

	cfg := sapmcpconfig.SAPSystem{
		Host:     dest.URL,
		User:     dest.User,
		Password: dest.Password,
		Client:   sapClientNumber,
	}
	return newSAP(cfg, transport, btpingo.NewLogonBreaker()), nil
}

// Readiness returns the /readyz handler: Probe, gated by the breaker. The gate
// answers "not ready" without calling SAP while the breaker refuses calls and
// drops a cached "ready" as soon as a review call opens it, so /readyz never
// reports ready while the technical user's logon is being rejected.
func (s *SAP) Readiness() *btpingo.Readiness {
	return btpingo.NewReadiness(s.Probe, btpingo.WithReadinessGate(s.Breaker.Gate))
}

// newSAP wires the client and the probe to one breaker-guarded transport.
// Split from NewFromBTPEnv so tests can hand in a plain transport.
func newSAP(cfg sapmcpconfig.SAPSystem, base http.RoundTripper, breaker *btpingo.LogonBreaker) *SAP {
	guarded := &breakerTransport{breaker: breaker, destName: destinationName, next: base}
	client := adt.NewClientWithTransport(cfg, guarded)
	return &SAP{
		Client:  client,
		Breaker: breaker,
		Probe:   adtProbe(client),
	}
}
