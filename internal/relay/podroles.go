package relay

import (
	"fmt"
	"net/http"
	"strings"
)

// Pod roles for the split Kubernetes topology (deploy/helm/langstroth-relay):
//
//   - LANGSTROTH_RELAY_ROUTES=tunnel makes a process serve only the tunnel
//     (/v1/tunnel/*) plus /v1/health and /metrics. The tunnel pod would
//     otherwise also answer pairing, contacts and workspace routes, a third
//     in-process pairing store beside relay-sync's for anything that reaches
//     its Service directly.
//   - LANGSTROTH_RELAY_ROUTES=sync and =pairing split the rest when relay-sync
//     runs several replicas on one Postgres store. Pairing codes
//     (/v1/pair), approval mailboxes (/v1/mailboxes/*) and short link codes
//     (/v1/link-codes/*) live in process, so one pairing pod serves exactly
//     those (plus /v1/health and /metrics), and every sync replica answers
//     them with 404 instead of keeping a second, disconnected copy.
//   - APNs settings on a process with the tunnel off are refused: push only
//     ever goes out through the tunnel, so an APNs key there (for example an
//     inline LANGSTROTH_RELAY_APNS_KEY in a Secret shared with relay-sync) is a key
//     where it can only leak.

const (
	routesTunnel  = "tunnel"
	routesSync    = "sync"
	routesPairing = "pairing"
)

// processLocalRoute reports whether path is served from state held in the
// process (pairing codes, mailboxes, link codes), not from the store.
func processLocalRoute(p string) bool {
	return p == "/v1/pair" || strings.HasPrefix(p, "/v1/pair/") ||
		p == "/v1/mailboxes" || strings.HasPrefix(p, "/v1/mailboxes/") ||
		strings.HasPrefix(p, "/v1/link-codes/")
}

// routesConfigError validates LANGSTROTH_RELAY_ROUTES against the tunnel mode.
func routesConfigError(get func(string) string) error {
	switch r := strings.ToLower(strings.TrimSpace(get("LANGSTROTH_RELAY_ROUTES"))); r {
	case "", "all", routesSync, routesPairing:
		return nil
	case routesTunnel:
		if tunnelOff(get) {
			return fmt.Errorf("LANGSTROTH_RELAY_ROUTES=tunnel with LANGSTROTH_RELAY_TUNNEL off would serve nothing")
		}
		return nil
	default:
		return fmt.Errorf("LANGSTROTH_RELAY_ROUTES=%q: use all, tunnel, sync or pairing", r)
	}
}

func tunnelOff(get func(string) string) bool {
	m := strings.ToLower(strings.TrimSpace(get("LANGSTROTH_RELAY_TUNNEL")))
	return m == "" || m == TunnelOff
}

// apnsWithoutTunnelError refuses push credentials (the APNs key, the FCM
// service-account key) on a process whose tunnel is off.
func apnsWithoutTunnelError(get func(string) string) error {
	if !tunnelOff(get) {
		return nil
	}
	for _, k := range []string{"LANGSTROTH_RELAY_APNS_KEY", "LANGSTROTH_RELAY_APNS_KEY_FILE", "LANGSTROTH_RELAY_APNS_KEY_ID", "LANGSTROTH_RELAY_APNS_TEAM_ID", "LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE"} {
		if strings.TrimSpace(get(k)) != "" {
			return fmt.Errorf("%s is set but the tunnel is off on this process: push keys belong only on the tunnel pod (push goes out through the tunnel); remove it here", k)
		}
	}
	return nil
}

// restrictRoutes wraps h per LANGSTROTH_RELAY_ROUTES.
func restrictRoutes(h http.Handler, get func(string) string) http.Handler {
	var serve func(p string) bool
	switch strings.ToLower(strings.TrimSpace(get("LANGSTROTH_RELAY_ROUTES"))) {
	case routesTunnel:
		serve = func(p string) bool { return strings.HasPrefix(p, "/v1/tunnel/") }
	case routesPairing:
		serve = processLocalRoute
	case routesSync:
		serve = func(p string) bool { return !processLocalRoute(p) }
	default:
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if serve(p) || p == "/v1/health" || p == "/metrics" {
			h.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}
