package relay

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestTunnelOnlyRoutes(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	h := restrictRoutes(inner, env(map[string]string{"LANGSTROTH_RELAY_ROUTES": "tunnel"}))
	for path, want := range map[string]int{
		"/v1/tunnel/connect": 299, "/v1/tunnel/info": 299, "/v1/health": 299, "/metrics": 299,
		"/v1/pair": 404, "/v1/pair/ABCD": 404, "/v1/contacts/x": 404, "/v1/workspaces/w/envelopes": 404, "/": 404, "/v1/tunnelx": 404,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
	}
	all := restrictRoutes(inner, env(nil))
	rec := httptest.NewRecorder()
	all.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/pair", nil))
	if rec.Code != 299 {
		t.Fatal("default must serve every route")
	}
}

func TestRoutesAndAPNsConfig(t *testing.T) {
	if routesConfigError(env(map[string]string{"LANGSTROTH_RELAY_ROUTES": "tunnel"})) == nil {
		t.Error("tunnel-only routes with the tunnel off must be refused")
	}
	if routesConfigError(env(map[string]string{"LANGSTROTH_RELAY_ROUTES": "tunnel", "LANGSTROTH_RELAY_TUNNEL": "open"})) != nil {
		t.Error("tunnel-only with the tunnel on is fine")
	}
	if routesConfigError(env(map[string]string{"LANGSTROTH_RELAY_ROUTES": "bogus"})) == nil {
		t.Error("unknown routes value must be refused")
	}
	if apnsWithoutTunnelError(env(map[string]string{"LANGSTROTH_RELAY_APNS_KEY": "-----BEGIN"})) == nil {
		t.Error("an inline APNs key on a tunnel-off (sync) process must be refused")
	}
	if apnsWithoutTunnelError(env(map[string]string{"LANGSTROTH_RELAY_APNS_KEY": "k", "LANGSTROTH_RELAY_TUNNEL": "allowlist"})) != nil {
		t.Error("APNs on the tunnel pod is fine")
	}
	if apnsWithoutTunnelError(env(map[string]string{"LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE": "/secrets/fcm.json"})) == nil {
		t.Error("an FCM key on a tunnel-off (sync) process must be refused")
	}
	if apnsWithoutTunnelError(env(map[string]string{"LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE": "/secrets/fcm.json", "LANGSTROTH_RELAY_TUNNEL": "open"})) != nil {
		t.Error("FCM on the tunnel pod is fine")
	}
	if apnsWithoutTunnelError(env(nil)) != nil {
		t.Error("no APNs, no error")
	}
}

// With several relay-sync replicas, the routes whose state lives in the
// process are served by one pairing pod only; the replicas 404 them rather
// than keep a second, disconnected copy.
func TestSyncAndPairingRoutes(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	local := []string{"/v1/pair", "/v1/pair/ABCD", "/v1/mailboxes/m", "/v1/mailboxes/m/requests/r/msgs", "/v1/link-codes/X"}
	shared := []string{"/v1/workspaces/w/envelopes", "/v1/workspaces/w/events", "/v1/capabilities", "/v1/contacts/x", "/v1/pairing", "/v1/tunnel/info"}
	for role, serves := range map[string][]string{"pairing": local, "sync": shared} {
		h := restrictRoutes(inner, env(map[string]string{"LANGSTROTH_RELAY_ROUTES": role}))
		other := shared
		if role == "sync" {
			other = local
		}
		for _, p := range serves {
			if code := serveCode(h, p); code != 299 {
				t.Errorf("%s: %s answered %d, want served", role, p, code)
			}
		}
		for _, p := range other {
			if code := serveCode(h, p); code != 404 {
				t.Errorf("%s: %s answered %d, want 404", role, p, code)
			}
		}
		for _, p := range []string{"/v1/health", "/metrics"} {
			if code := serveCode(h, p); code != 299 {
				t.Errorf("%s: %s answered %d", role, p, code)
			}
		}
		if err := routesConfigError(env(map[string]string{"LANGSTROTH_RELAY_ROUTES": role})); err != nil {
			t.Errorf("%s refused: %v", role, err)
		}
	}
}

func serveCode(h http.Handler, path string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code
}
