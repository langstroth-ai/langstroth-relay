package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/langstroth-ai/langstroth-relay/internal/fcm/fcmfake"
)

const (
	fcmTestProject = "ligus-relay-test"
	fcmTestEmail   = "relay-push@ligus-relay-test.iam.gserviceaccount.com"
	fcmTestApp     = "ai.ligus.app"
	fcmTestToken   = "dGVzdA:APA91bThrowawayRegistrationToken_0123456789-abc"
)

// testFCMKey writes a throwaway service-account key (generated per test,
// owner-only) and returns its path and the public key a fake should trust.
func testFCMKey(t *testing.T) (string, *fcmfake.Server) {
	t.Helper()
	js, pub, err := fcmfake.NewServiceAccount(fcmTestProject, fcmTestEmail)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fcm-service-account.json")
	if err := os.WriteFile(path, js, 0o600); err != nil {
		t.Fatal(err)
	}
	f := fcmfake.New(fcmTestProject, fcmTestEmail, pub)
	t.Cleanup(f.Close)
	return path, f
}

// wireFake points a built-in FCM sender at the fake.
func wireFake(s *FCMPushSender, f *fcmfake.Server) {
	s.Client.HTTP, s.Client.Endpoint, s.Client.TokenURL = f.Client(), f.URL, f.TokenURL()
}

func setFCMEnv(t *testing.T, path string) {
	t.Setenv("LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE", path)
	t.Setenv("LANGSTROTH_RELAY_FCM_APPS", fcmTestApp+",ai.ligus.app.debug")
}

func TestFCMSenderFromEnv(t *testing.T) {
	path, _ := testFCMKey(t)
	full := func() map[string]string {
		return map[string]string{"LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE": path, "LANGSTROTH_RELAY_FCM_APPS": " ai.ligus.app , ai.ligus.app.debug, ai.ligus.app ,"}
	}
	if s, err := fcmPushSenderFrom(envMap(nil)); s != nil || err != nil {
		t.Fatalf("unset must mean off: %v %v", s, err)
	}
	s, err := fcmPushSenderFrom(envMap(full()))
	if err != nil || s == nil || s.Client.ProjectID != fcmTestProject || strings.Join(s.Apps, ",") != "ai.ligus.app,ai.ligus.app.debug" {
		t.Fatalf("config: %+v %v", s, err)
	}
	over := full()
	over["LANGSTROTH_RELAY_FCM_PROJECT_ID"] = "other-project-1"
	if s, err := fcmPushSenderFrom(envMap(over)); err != nil || s.Client.ProjectID != "other-project-1" {
		t.Fatalf("project override: %v", err)
	}
	for name, mod := range map[string]func(map[string]string){
		"no apps":     func(m map[string]string) { delete(m, "LANGSTROTH_RELAY_FCM_APPS") },
		"no key file": func(m map[string]string) { delete(m, "LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE") },
		"bad app":     func(m map[string]string) { m["LANGSTROTH_RELAY_FCM_APPS"] = "ai.ligus.app,not a package" },
		"bad project": func(m map[string]string) { m["LANGSTROTH_RELAY_FCM_PROJECT_ID"] = "../../v1/x" },
		"missing": func(m map[string]string) {
			m["LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE"] = filepath.Join(t.TempDir(), "nope.json")
		},
	} {
		m := full()
		mod(m)
		if _, err := fcmPushSenderFrom(envMap(m)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	m := full()
	delete(m, "LANGSTROTH_RELAY_FCM_APPS")
	if _, err := fcmPushSenderFrom(envMap(m)); err == nil || !strings.Contains(err.Error(), "LANGSTROTH_RELAY_FCM_APPS") {
		t.Fatalf("partial config should name what's missing: %v", err)
	}

	// A key file others can read is refused; group read (Kubernetes fsGroup) is fine.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fcmPushSenderFrom(envMap(full())); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("world-readable key accepted: %v", err)
	}
	_ = os.Chmod(path, 0o440)
	if _, err := fcmPushSenderFrom(envMap(full())); err != nil {
		t.Fatalf("0440 (fsGroup) refused: %v", err)
	}
	_ = os.Chmod(path, 0o600)

	// A file that isn't a key fails without echoing it.
	junk := filepath.Join(t.TempDir(), "junk.json")
	_ = os.WriteFile(junk, []byte(`{"type":"service_account","client_email":"a@b","private_key":"c2VjcmV0LW1hdGVyaWFs"}`), 0o600)
	m = full()
	m["LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE"] = junk
	if _, err := fcmPushSenderFrom(envMap(m)); err == nil || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Fatalf("a bad key must fail without echoing it: %v", err)
	}
}

// registerToken connects the phone once with the given auth members, so the
// relay stores its push token, then lets the host turn the session down.
func registerToken(t *testing.T, env *tunnelEnv, h *fakeHost, p *fakePhone, extra map[string]any) {
	t.Helper()
	now := time.Now().Unix()
	phone := p.connect(t, env, h.id, h.cred(p.pid, p.pub(), now, now+86400), extra)
	o := h.next("open")
	h.send(map[string]any{"t": "reject", "sid": o["sid"], "code": "host_rejected"})
	expectClose(t, phone, 4010)
}

func fcmReg(token, app string) map[string]any {
	return map[string]any{"push": map[string]any{"provider": "fcm", "token": token, "app": app}}
}

func tunnelInfo(t *testing.T, env *tunnelEnv) map[string]any {
	t.Helper()
	res, err := http.Get(env.ts.URL + "/v1/tunnel/info")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var info map[string]any
	_ = json.NewDecoder(res.Body).Decode(&info)
	return info
}

// T-push through the FCM sender: a relay configured only by env reports
// push and pushProviders ["fcm"], forwards the host's ciphertext to (fake) FCM
// as a data-only message, and forgets a token FCM calls UNREGISTERED.
func TestTunnel_PushViaEnvFCM(t *testing.T) {
	path, f := testFCMKey(t)
	setFCMEnv(t, path)
	env := newTunnelEnv(t, nil, nil, nil)
	sender, ok := env.hub.push.(*FCMPushSender)
	if !ok {
		t.Fatalf("env FCM config didn't install the built-in sender: %T", env.hub.push)
	}
	wireFake(sender, f)

	info := tunnelInfo(t, env)
	if info["push"] != true || info["billing"] != "none" || len(info["pushProviders"].([]any)) != 1 || info["pushProviders"].([]any)[0] != "fcm" {
		t.Fatalf("info: %v", info)
	}
	h := newFakeHost(t, env)
	if w := h.connect(); w["push"] != true {
		t.Fatalf("welcome: %v", w)
	}
	p := newFakePhone()
	registerToken(t, env, h, p, fcmReg(fcmTestToken, fcmTestApp))
	tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, p.pid)
	if tok == nil || tok.Provider != "fcm" || tok.Token != fcmTestToken || tok.App != fcmTestApp || tok.Env != "" {
		t.Fatalf("stored token: %+v", tok)
	}

	ct := []byte("opaque-ciphertext-from-the-host")
	if a := h.request(map[string]any{"t": "push", "id": "1", "pid": p.pid, "ct": b64u(ct), "prio": "high", "collapse": "c0llapse"}); a["ok"] != true {
		t.Fatalf("push: %v", a)
	}
	f.Mu.Lock()
	body := string(f.Raw[0])
	f.Mu.Unlock()
	want := `{"message":{"token":"` + fcmTestToken + `","data":{"v":"1","hid":"` + h.id + `","pid":"` + p.pid + `","ct":"` + b64u(ct) + `"},` +
		`"android":{"priority":"HIGH","ttl":"3600s","collapse_key":"c0llapse","restricted_package_name":"` + fcmTestApp + `"}}}`
	if body != want {
		t.Fatalf("payload\n got %s\nwant %s", body, want)
	}
	// Default priority is normal.
	if a := h.request(map[string]any{"t": "push", "id": "2", "pid": p.pid, "ct": b64u(ct)}); a["ok"] != true {
		t.Fatalf("push: %v", a)
	}
	f.Mu.Lock()
	if !strings.Contains(string(f.Raw[1]), `"priority":"NORMAL"`) || strings.Contains(string(f.Raw[1]), "collapse_key") {
		t.Fatalf("normal push: %s", f.Raw[1])
	}
	f.Mu.Unlock()

	// FCM says the token is dead: push_failed, and the relay forgets it.
	f.Script(fcmfake.Reply{Status: 404, GRPCStatus: "NOT_FOUND", ErrorCode: "UNREGISTERED"})
	if a := h.request(map[string]any{"t": "push", "id": "3", "pid": p.pid, "ct": b64u(ct)}); a["code"] != "push_failed" {
		t.Fatalf("dead token: %v", a)
	}
	if got, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, p.pid); got != nil {
		t.Fatalf("dead token kept: %v", got)
	}
	if a := h.request(map[string]any{"t": "push", "id": "4", "pid": p.pid, "ct": b64u(ct)}); a["code"] != "no_push_token" {
		t.Fatalf("after forgetting: %v", a)
	}
	// The phone re-registers on its next connect.
	registerToken(t, env, h, p, fcmReg(fcmTestToken+"2", fcmTestApp))
	if a := h.request(map[string]any{"t": "push", "id": "5", "pid": p.pid, "ct": b64u(ct)}); a["ok"] != true {
		t.Fatalf("after re-registering: %v", a)
	}
}

// 429 → the host is acked rate_limited, the relay backs off that phone
// (Retry-After, without calling FCM in between) and keeps the token.
func TestTunnel_FCMRateLimitBackoff(t *testing.T) {
	path, f := testFCMKey(t)
	setFCMEnv(t, path)
	env := newTunnelEnv(t, nil, nil, func(l *tunnelLimits) { l.PushRate, l.PushBurst = 0, 0 })
	sender := env.hub.push.(*FCMPushSender)
	wireFake(sender, f)
	now := time.Now()
	sender.Client.Now = func() time.Time { return now }
	h := newFakeHost(t, env)
	h.connect()
	p, q := newFakePhone(), newFakePhone()
	registerToken(t, env, h, p, fcmReg(fcmTestToken, fcmTestApp))
	registerToken(t, env, h, q, fcmReg(fcmTestToken+"-other", fcmTestApp))
	ct := b64u([]byte("x"))

	f.Script(fcmfake.Reply{Status: 429, GRPCStatus: "RESOURCE_EXHAUSTED", ErrorCode: "QUOTA_EXCEEDED", RetryAfter: "60"})
	a := h.request(map[string]any{"t": "push", "id": "1", "pid": p.pid, "ct": ct, "diag": true})
	if a["code"] != "rate_limited" || !strings.Contains(a["detail"].(string), "QUOTA_EXCEEDED") {
		t.Fatalf("429: %v", a)
	}
	if a := h.request(map[string]any{"t": "push", "id": "2", "pid": p.pid, "ct": ct, "diag": true}); a["code"] != "rate_limited" || !strings.Contains(a["detail"].(string), "backing off") {
		t.Fatalf("during backoff: %v", a)
	}
	f.Mu.Lock()
	if len(f.Raw) != 1 {
		t.Fatalf("FCM called %d times during the backoff, want 1", len(f.Raw))
	}
	f.Mu.Unlock()
	// Another phone isn't held back.
	if a := h.request(map[string]any{"t": "push", "id": "3", "pid": q.pid, "ct": ct}); a["ok"] != true {
		t.Fatalf("other phone: %v", a)
	}
	if tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, p.pid); tok == nil {
		t.Fatal("a rate-limited token must be kept")
	}
	now = now.Add(61 * time.Second)
	if a := h.request(map[string]any{"t": "push", "id": "4", "pid": p.pid, "ct": ct}); a["ok"] != true {
		t.Fatalf("after Retry-After: %v", a)
	}

	// Without Retry-After: 30 s, then doubling.
	f.Script(fcmfake.Reply{Status: 429, GRPCStatus: "RESOURCE_EXHAUSTED"})
	if a := h.request(map[string]any{"t": "push", "id": "5", "pid": p.pid, "ct": ct, "diag": true}); a["code"] != "rate_limited" || !strings.Contains(a["detail"].(string), "backing off 30 s") {
		t.Fatalf("429 without Retry-After: %v", a)
	}
	now = now.Add(29 * time.Second)
	if a := h.request(map[string]any{"t": "push", "id": "6", "pid": p.pid, "ct": ct}); a["code"] != "rate_limited" {
		t.Fatalf("29 s into a 30 s backoff: %v", a)
	}
	now = now.Add(2 * time.Second)
	f.Script(fcmfake.Reply{Status: 429, GRPCStatus: "RESOURCE_EXHAUSTED"})
	if a := h.request(map[string]any{"t": "push", "id": "7", "pid": p.pid, "ct": ct}); a["code"] != "rate_limited" {
		t.Fatalf("second 429: %v", a)
	}
	now = now.Add(31 * time.Second)
	if a := h.request(map[string]any{"t": "push", "id": "8", "pid": p.pid, "ct": ct}); a["code"] != "rate_limited" {
		t.Fatalf("the second backoff should be 60 s: %v", a)
	}
	now = now.Add(30 * time.Second)
	if a := h.request(map[string]any{"t": "push", "id": "9", "pid": p.pid, "ct": ct}); a["ok"] != true {
		t.Fatalf("after the second backoff: %v", a)
	}
}

// Both services on: pushProviders lists both and each phone's push goes to
// its own service; a phone switching provider is routed by its newest token.
func TestTunnel_PushProviderSelection(t *testing.T) {
	keyPath, _ := testP8(t)
	t.Setenv("LANGSTROTH_RELAY_APNS_KEY_FILE", keyPath)
	t.Setenv("LANGSTROTH_RELAY_APNS_KEY_ID", "KEYID12345")
	t.Setenv("LANGSTROTH_RELAY_APNS_TEAM_ID", "TEAMID1234")
	t.Setenv("LANGSTROTH_RELAY_APNS_TOPIC", "com.example.ligus")
	path, f := testFCMKey(t)
	setFCMEnv(t, path)
	a, apnsSrv := newFakeAPNs(t)

	env := newTunnelEnv(t, nil, nil, nil)
	d, ok := env.hub.push.(*PushDispatcher)
	if !ok || d.APNs == nil || d.FCM == nil {
		t.Fatalf("both configured should install the dispatcher: %T", env.hub.push)
	}
	d.APNs.Client.HTTP, d.APNs.Client.ProductionURL, d.APNs.Client.SandboxURL = apnsSrv.Client(), apnsSrv.URL, apnsSrv.URL+"/sandbox"
	wireFake(d.FCM, f)
	if pp := tunnelInfo(t, env)["pushProviders"].([]any); len(pp) != 2 || pp[0] != "apns" || pp[1] != "fcm" {
		t.Fatalf("pushProviders: %v", pp)
	}

	h := newFakeHost(t, env)
	h.connect()
	iphone, android := newFakePhone(), newFakePhone()
	apnsTok := strings.Repeat("0f", 32)
	registerToken(t, env, h, iphone, map[string]any{"apns": map[string]any{"token": apnsTok, "env": "production"}})
	registerToken(t, env, h, android, fcmReg(fcmTestToken, fcmTestApp))
	ct := b64u([]byte("ct"))
	for i, pid := range []string{iphone.pid, android.pid} {
		if r := h.request(map[string]any{"t": "push", "id": string(rune('a' + i)), "pid": pid, "ct": ct}); r["ok"] != true {
			t.Fatalf("push %d: %v", i, r)
		}
	}
	a.mu.Lock()
	f.Mu.Lock()
	if len(a.reqs) != 1 || a.reqs[0].URL.Path != "/3/device/"+apnsTok || len(f.Raw) != 1 || !strings.Contains(string(f.Raw[0]), fcmTestToken) {
		t.Fatalf("routing: apns %d, fcm %d", len(a.reqs), len(f.Raw))
	}
	f.Mu.Unlock()
	a.mu.Unlock()

	// The same phone (pid) now registers an FCM token: it replaces the APNs one.
	registerToken(t, env, h, iphone, fcmReg(fcmTestToken+"-new", fcmTestApp))
	if r := h.request(map[string]any{"t": "push", "id": "c", "pid": iphone.pid, "ct": ct}); r["ok"] != true {
		t.Fatalf("after switching: %v", r)
	}
	a.mu.Lock()
	f.Mu.Lock()
	if len(a.reqs) != 1 || len(f.Raw) != 2 || !strings.Contains(string(f.Raw[1]), fcmTestToken+"-new") {
		t.Fatalf("switch routing: apns %d, fcm %d", len(a.reqs), len(f.Raw))
	}
	f.Mu.Unlock()
	a.mu.Unlock()

	// An app this relay doesn't push to: push_failed with the fix, token kept.
	other := newFakePhone()
	registerToken(t, env, h, other, fcmReg(fcmTestToken, "com.someone.else"))
	if r := h.request(map[string]any{"t": "push", "id": "d", "pid": other.pid, "ct": ct, "diag": true}); r["code"] != "push_failed" ||
		!strings.Contains(r["detail"].(string), "LANGSTROTH_RELAY_FCM_APPS") {
		t.Fatalf("app not allowed: %v", r)
	}
	if tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, other.pid); tok == nil {
		t.Fatal("a token for a non-allowed app must be kept (the relay's config is what's missing)")
	}
	// push: null clears whatever is stored.
	registerToken(t, env, h, android, map[string]any{"push": nil})
	if tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, android.pid); tok != nil {
		t.Fatalf("push:null kept %v", tok)
	}
}

// A provider the relay has no sender for is refused for that phone only
// (push_failed), never push_unavailable, which turns push off host-wide.
func TestTunnel_PushProviderNotConfigured(t *testing.T) {
	keyPath, _ := testP8(t)
	t.Setenv("LANGSTROTH_RELAY_APNS_KEY_FILE", keyPath)
	t.Setenv("LANGSTROTH_RELAY_APNS_KEY_ID", "KEYID12345")
	t.Setenv("LANGSTROTH_RELAY_APNS_TEAM_ID", "TEAMID1234")
	t.Setenv("LANGSTROTH_RELAY_APNS_TOPIC", "com.example.ligus")
	a, apnsSrv := newFakeAPNs(t)
	env := newTunnelEnv(t, nil, nil, nil)
	s := env.hub.push.(*APNsPushSender)
	s.Client.HTTP, s.Client.ProductionURL = apnsSrv.Client(), apnsSrv.URL
	if pp := tunnelInfo(t, env)["pushProviders"].([]any); len(pp) != 1 || pp[0] != "apns" {
		t.Fatalf("pushProviders: %v", pp)
	}
	h := newFakeHost(t, env)
	h.connect()
	p := newFakePhone()
	registerToken(t, env, h, p, fcmReg(fcmTestToken, fcmTestApp))
	if r := h.request(map[string]any{"t": "push", "id": "1", "pid": p.pid, "ct": b64u([]byte("x")), "diag": true}); r["code"] != "push_failed" ||
		!strings.Contains(r["detail"].(string), "no fcm sender") {
		t.Fatalf("fcm token on an APNs-only relay: %v", r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.reqs) != 0 {
		t.Fatal("an FCM token must never reach APNs")
	}
}

func TestTunnel_PushMemberValidation(t *testing.T) {
	env := newTunnelEnv(t, nil, &fakePush{}, nil)
	h := newFakeHost(t, env)
	h.connect()
	now := time.Now().Unix()
	bad := map[string]map[string]any{
		"unknown provider": {"push": map[string]any{"provider": "unifiedpush", "token": "x", "app": fcmTestApp}},
		"apns via push":    {"push": map[string]any{"provider": "apns", "token": "00ff", "app": fcmTestApp}},
		"oversize token":   fcmReg(strings.Repeat("a", 4097), fcmTestApp),
		"empty token":      fcmReg("", fcmTestApp),
		"space in token":   fcmReg("a b", fcmTestApp),
		"no app":           {"push": map[string]any{"provider": "fcm", "token": "x"}},
		"bad app":          fcmReg("x", "not/a.package"),
		"not an object":    {"push": "fcm:x"},
		"both members":     {"push": map[string]any{"provider": "fcm", "token": "x", "app": fcmTestApp}, "apns": map[string]any{"token": "00ff", "env": "production"}},
		"apns null + push": {"push": map[string]any{"provider": "fcm", "token": "x", "app": fcmTestApp}, "apns": nil},
	}
	for name, extra := range bad {
		p := newFakePhone()
		c := p.connect(t, env, h.id, h.cred(p.pid, p.pub(), now, now+86400), extra)
		expectClose(t, c, 4000)
		if tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, p.pid); tok != nil {
			t.Fatalf("%s: stored %v", name, tok)
		}
	}
	// Valid: the longest token.
	p := newFakePhone()
	registerToken(t, env, h, p, fcmReg(strings.Repeat("a", 4096), fcmTestApp))
	if tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, p.pid); tok == nil || len(tok.Token) != 4096 {
		t.Fatal("4096-character token refused")
	}
	// Absent leaves the stored token alone.
	registerToken(t, env, h, p, nil)
	if tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, p.pid); tok == nil {
		t.Fatal("a connect without push cleared the token")
	}
}

// Revocation drops an FCM token like an APNs one (§13.2).
func TestTunnel_RevokeDropsFCMToken(t *testing.T) {
	env := newTunnelEnv(t, nil, &fakePush{}, nil)
	h := newFakeHost(t, env)
	h.connect()
	p := newFakePhone()
	registerToken(t, env, h, p, fcmReg(fcmTestToken, fcmTestApp))
	if a := h.request(map[string]any{"t": "revoke", "id": "r", "pid": p.pid, "exp": time.Now().Unix() + 86400}); a["ok"] != true {
		t.Fatalf("revoke: %v", a)
	}
	if tok, _ := env.hub.store.TunnelPushToken(context.Background(), h.id, p.pid); tok != nil {
		t.Fatal("revocation kept the FCM token")
	}
}

// APNs regression: an APNs-only relay keeps its exact behaviour, now with
// pushProviders ["apns"], and an APNs token is stored as provider apns.
func TestTunnel_APNsUnchangedWithProviders(t *testing.T) {
	push := &fakePush{}
	env := newTunnelEnv(t, nil, push, nil)
	info := tunnelInfo(t, env)
	if info["push"] != true || len(info["pushProviders"].([]any)) != 1 || info["pushProviders"].([]any)[0] != "apns" {
		t.Fatalf("an injected sender that doesn't list providers is APNs: %v", info)
	}
	h := newFakeHost(t, env)
	h.connect()
	p := newFakePhone()
	registerToken(t, env, h, p, map[string]any{"apns": map[string]any{"token": "ABCD", "env": "development", "topic": "com.example.ligus"}})
	if a := h.request(map[string]any{"t": "push", "id": "1", "pid": p.pid, "ct": b64u([]byte("x"))}); a["ok"] != true {
		t.Fatalf("push: %v", a)
	}
	push.mu.Lock()
	defer push.mu.Unlock()
	if push.token.Token != "abcd" || push.token.Env != "development" || push.token.Topic != "com.example.ligus" || push.token.ProviderName() != "apns" || push.token.App != "" {
		t.Fatalf("apns token: %+v", push.token)
	}

	off := newTunnelEnv(t, nil, nil, nil)
	if pp, ok := tunnelInfo(t, off)["pushProviders"].([]any); !ok || len(pp) != 0 {
		t.Fatalf("no sender: pushProviders %v", pp)
	}
}

// A memory-store snapshot written by v0.5.0 (push tokens without provider)
// loads as APNs, and FCM tokens round-trip.
func TestTunnelStore_SnapshotFromV050(t *testing.T) {
	dir := t.TempDir()
	v050 := `{"workspaces":{},"directory":{},"accounts":{},"loginIndex":{},"friendRequests":{},"friendEdges":null,
"tunnel":{"hosts":{"h1":{"hostId":"h1","pub":"AQID","createdAt":1,"lastSeen":2,"active":true}},
"pushTokens":[{"host":"h1","pid":"p1","token":{"token":"abcd","env":"production","topic":"com.example.ligus"},"updatedAt":5}]}}`
	if err := os.WriteFile(filepath.Join(dir, snapshotFile), []byte(v050), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newMemoryStoreWithPersistence(dir)
	ctx := context.Background()
	tok, _ := s.TunnelPushToken(ctx, "h1", "p1")
	if tok == nil || tok.Token != "abcd" || tok.Topic != "com.example.ligus" || tok.ProviderName() != "apns" {
		t.Fatalf("v0.5.0 token: %+v", tok)
	}
	_ = s.SetTunnelPushToken(ctx, "h1", "p2", &PushToken{Provider: "fcm", Token: fcmTestToken, App: fcmTestApp}, 6)
	if err := s.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	r := newMemoryStoreWithPersistence(dir)
	if tok, _ := r.TunnelPushToken(ctx, "h1", "p2"); tok == nil || tok.Provider != "fcm" || tok.Token != fcmTestToken || tok.App != fcmTestApp {
		t.Fatalf("fcm token after restart: %+v", tok)
	}
	if tok, _ := r.TunnelPushToken(ctx, "h1", "p1"); tok == nil || tok.ProviderName() != "apns" {
		t.Fatalf("apns token after restart: %+v", tok)
	}
}

// v0.5.0's relay_tunnel_push_tokens (no provider/app columns), migrated
// forward in place: existing rows read as APNs, FCM rows round-trip.
const v050PushTokensSQL = `
DROP TABLE IF EXISTS relay_tunnel_push_tokens;
CREATE TABLE relay_tunnel_push_tokens (
  host_id    TEXT NOT NULL,
  pid        TEXT NOT NULL,
  token      TEXT NOT NULL,
  env        TEXT NOT NULL,
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (host_id, pid)
);
ALTER TABLE relay_tunnel_push_tokens ADD COLUMN IF NOT EXISTS topic TEXT NOT NULL DEFAULT '';
INSERT INTO relay_tunnel_push_tokens (host_id, pid, token, env, topic, updated_at) VALUES ('h1', 'p1', 'abcd', 'production', 'com.example.ligus', 5);
`

func TestTunnelStore_PostgresMigrationFromV050(t *testing.T) {
	ps := pgStore(t)
	ctx := context.Background()
	if _, err := ps.pool.Exec(ctx, v050PushTokensSQL); err != nil {
		t.Fatal(err)
	}
	// Restart: the current schema runs over the old table.
	st, err := newPostgresStore(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer st.Close()
	s := st.(*postgresStore)
	tok, err := s.TunnelPushToken(ctx, "h1", "p1")
	if err != nil || tok == nil || tok.Token != "abcd" || tok.Env != "production" || tok.Topic != "com.example.ligus" || tok.Provider != "apns" || tok.App != "" {
		t.Fatalf("v0.5.0 row: %+v %v", tok, err)
	}
	if err := s.SetTunnelPushToken(ctx, "h1", "p2", &PushToken{Provider: "fcm", Token: fcmTestToken, App: fcmTestApp}, 6); err != nil {
		t.Fatal(err)
	}
	if tok, _ := s.TunnelPushToken(ctx, "h1", "p2"); tok == nil || tok.Provider != "fcm" || tok.Token != fcmTestToken || tok.App != fcmTestApp {
		t.Fatalf("fcm row: %+v", tok)
	}
	// Updating p1 to FCM, then back to APNs, rewrites every column.
	_ = s.SetTunnelPushToken(ctx, "h1", "p1", &PushToken{Provider: "fcm", Token: "t2", App: fcmTestApp}, 7)
	_ = s.SetTunnelPushToken(ctx, "h1", "p1", &PushToken{Provider: "apns", Token: "ef01", Env: "development"}, 8)
	if tok, _ := s.TunnelPushToken(ctx, "h1", "p1"); tok == nil || tok.Provider != "apns" || tok.App != "" || tok.Env != "development" {
		t.Fatalf("update: %+v", tok)
	}
	// Running the migration again is a no-op.
	st2, err := newPostgresStore(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	st2.Close()
	// Revocation drops an FCM row.
	_ = s.RevokeTunnelPhone(ctx, "h1", "p2", 100)
	if tok, _ := s.TunnelPushToken(ctx, "h1", "p2"); tok != nil {
		t.Fatal("revoke kept the FCM token")
	}
}
