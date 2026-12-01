package fcm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/langstroth-ai/langstroth-relay/internal/fcm"
	"github.com/langstroth-ai/langstroth-relay/internal/fcm/fcmfake"
)

const (
	project = "ligus-test-1"
	email   = "relay@ligus-test-1.iam.gserviceaccount.com"
	regTok  = "fK3x:APA91bTestTokenOnly-_abc123"
)

func setup(t *testing.T) (*fcm.Client, *fcmfake.Server, []byte) {
	t.Helper()
	js, pub, err := fcmfake.NewServiceAccount(project, email)
	if err != nil {
		t.Fatal(err)
	}
	sa, err := fcm.ParseServiceAccount(js)
	if err != nil {
		t.Fatal(err)
	}
	f := fcmfake.New(project, email, pub)
	t.Cleanup(f.Close)
	c := fcm.New(project, sa)
	c.HTTP, c.Endpoint, c.TokenURL = f.Client(), f.URL, f.TokenURL()
	return c, f, js
}

func msg() fcm.Message {
	return fcm.Message{Token: regTok, App: "ai.ligus.app", HostID: "2LGZFj2lCKlo49_pwPzGjw", PID: "lg7S2X1oS18S3AUMgTzRgQ",
		Ciphertext: []byte("opaque"), Collapse: "c0llapse", High: true}
}

func TestSendDataOnlyPayload(t *testing.T) {
	c, f, _ := setup(t)
	res, err := c.Send(context.Background(), msg())
	if err != nil || !res.OK() || !strings.HasPrefix(res.ID, "projects/"+project+"/messages/") {
		t.Fatalf("send: %+v %v", res, err)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	want := `{"message":{"token":"` + regTok + `","data":{"v":"1","hid":"2LGZFj2lCKlo49_pwPzGjw","pid":"lg7S2X1oS18S3AUMgTzRgQ","ct":"b3BhcXVl"},` +
		`"android":{"priority":"HIGH","ttl":"3600s","collapse_key":"c0llapse","restricted_package_name":"ai.ligus.app"}}}`
	if string(f.Raw[0]) != want {
		t.Fatalf("payload\n got %s\nwant %s", f.Raw[0], want)
	}
	m := f.Messages[0]["message"].(map[string]any)
	if _, has := m["notification"]; has {
		t.Fatal("a notification block lets Google see and show text")
	}
	if a := m["android"].(map[string]any); a["notification"] != nil {
		t.Fatal("android.notification must be absent")
	}
	if h := f.Headers[0].Get("authorization"); !strings.HasPrefix(h, "Bearer ya29.fake-") {
		t.Fatalf("auth header %q", h)
	}
}

func TestPriorityTTLAndCollapse(t *testing.T) {
	c, f, _ := setup(t)
	m := msg()
	m.High, m.Collapse, m.TTL = false, "", 90*time.Second
	if _, err := c.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	a := f.Messages[0]["message"].(map[string]any)["android"].(map[string]any)
	if a["priority"] != "NORMAL" || a["ttl"] != "90s" {
		t.Fatalf("android %v", a)
	}
	if _, has := a["collapse_key"]; has {
		t.Fatal("empty collapse must be omitted")
	}
}

func TestAccessTokenCachedAndRefreshedOn401(t *testing.T) {
	c, f, _ := setup(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if res, err := c.Send(ctx, msg()); err != nil || !res.OK() {
			t.Fatalf("send %d: %+v %v", i, res, err)
		}
	}
	f.Mu.Lock()
	if f.TokenCalls != 1 {
		t.Fatalf("token fetched %d times, want 1 (cached)", f.TokenCalls)
	}
	f.Mu.Unlock()
	f.RevokeAccessTokens()
	if res, err := c.Send(ctx, msg()); err != nil || !res.OK() {
		t.Fatalf("after revoke: %+v %v", res, err)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.TokenCalls != 2 {
		t.Fatalf("a 401 should refetch the token once; calls %d", f.TokenCalls)
	}
}

func TestAccessTokenRenewedNearExpiry(t *testing.T) {
	c, f, _ := setup(t)
	now := time.Now()
	c.Now = func() time.Time { return now }
	ctx := context.Background()
	_, _ = c.Send(ctx, msg())
	now = now.Add(56 * time.Minute) // within 5 min of the 1 h expiry
	_, _ = c.Send(ctx, msg())
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.TokenCalls != 2 {
		t.Fatalf("token calls %d, want 2", f.TokenCalls)
	}
}

func TestErrorMapping(t *testing.T) {
	c, f, _ := setup(t)
	ctx := context.Background()
	cases := []struct {
		r           fcmfake.Reply
		gone, limit bool
		retry       time.Duration
	}{
		{fcmfake.Reply{Status: 404, GRPCStatus: "NOT_FOUND", ErrorCode: "UNREGISTERED"}, true, false, 0},
		{fcmfake.Reply{Status: 400, GRPCStatus: "INVALID_ARGUMENT", ErrorCode: "UNREGISTERED"}, true, false, 0},
		{fcmfake.Reply{Status: 429, GRPCStatus: "RESOURCE_EXHAUSTED", ErrorCode: "QUOTA_EXCEEDED", RetryAfter: "120"}, false, true, 120 * time.Second},
		{fcmfake.Reply{Status: 429, GRPCStatus: "RESOURCE_EXHAUSTED"}, false, true, 0},
		{fcmfake.Reply{Status: 403, GRPCStatus: "PERMISSION_DENIED", ErrorCode: "SENDER_ID_MISMATCH"}, false, false, 0},
		{fcmfake.Reply{Status: 503, GRPCStatus: "UNAVAILABLE", ErrorCode: "UNAVAILABLE"}, false, false, 0},
		// A 404 without UNREGISTERED (a wrong project id) keeps the token.
		{fcmfake.Reply{Status: 404, GRPCStatus: "NOT_FOUND"}, false, false, 0},
		{fcmfake.Reply{Status: 400, GRPCStatus: "INVALID_ARGUMENT", ErrorCode: "INVALID_ARGUMENT"}, false, false, 0},
	}
	for i, cs := range cases {
		f.Script(cs.r)
		res, err := c.Send(ctx, msg())
		if err != nil || res.OK() || res.TokenGone() != cs.gone || res.RateLimited() != cs.limit || res.RetryAfter != cs.retry || res.Status != cs.r.Status {
			t.Fatalf("case %d: %+v %v", i, res, err)
		}
		if cs.r.ErrorCode != "" && res.Reason() != cs.r.ErrorCode {
			t.Fatalf("case %d: reason %q", i, res.Reason())
		}
	}
}

func TestOAuthFailureNeverEchoesSecrets(t *testing.T) {
	c, f, js := setup(t)
	// A different key than the fake trusts: the token endpoint refuses it.
	other, _, _ := fcmfake.NewServiceAccount(project, email)
	sa, _ := fcm.ParseServiceAccount(other)
	c.Account = sa
	_, err := c.Send(context.Background(), msg())
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("want invalid_grant: %v", err)
	}
	var raw map[string]string
	_ = json.Unmarshal(js, &raw)
	for _, secret := range []string{"PRIVATE KEY", raw["private_key"][40:80], "fake:", regTok} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if len(f.Raw) != 0 {
		t.Fatal("nothing should be sent without an access token")
	}
}

func TestTransportErrorHidesURL(t *testing.T) {
	c, f, _ := setup(t)
	f.Close()
	_, err := c.Send(context.Background(), msg())
	if err == nil || strings.Contains(err.Error(), f.URL) || strings.Contains(err.Error(), regTok) {
		t.Fatalf("transport error: %v", err)
	}
}

func TestNoRedirects(t *testing.T) {
	c, f, _ := setup(t)
	redir := http.NewServeMux()
	redir.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, f.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	srv := fcmfake.New(project, email, nil) // only for its TLS client; replaced handler below
	srv.Config.Handler = redir
	t.Cleanup(srv.Close)
	c.Endpoint = srv.URL
	res, err := c.Send(context.Background(), msg())
	if err != nil || res.Status != http.StatusTemporaryRedirect {
		t.Fatalf("redirect must not be followed: %+v %v", res, err)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if len(f.Raw) != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestParseServiceAccount(t *testing.T) {
	js, _, _ := fcmfake.NewServiceAccount(project, email)
	var m map[string]any
	_ = json.Unmarshal(js, &m)
	edit := func(k string, v any) []byte {
		c := map[string]any{}
		for kk, vv := range m {
			c[kk] = vv
		}
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		b, _ := json.Marshal(c)
		return b
	}
	sa, err := fcm.ParseServiceAccount(js)
	if err != nil || sa.ProjectID != project || sa.ClientEmail != email || sa.Key == nil {
		t.Fatalf("parse: %v %v", sa, err)
	}
	if s := sa.String(); strings.Contains(s, "PRIVATE") || !strings.Contains(s, email) {
		t.Fatalf("String: %s", s)
	}
	// Missing token_uri is fine (Google's is used).
	if _, err := fcm.ParseServiceAccount(edit("token_uri", nil)); err != nil {
		t.Fatal(err)
	}
	pk := m["private_key"].(string)
	bad := map[string][]byte{
		"not json":         []byte("{" + pk),
		"wrong type":       edit("type", "authorized_user"),
		"foreign tokenuri": edit("token_uri", "https://evil.example/token"),
		"no email":         edit("client_email", nil),
		"no key":           edit("private_key", nil),
		"garbage key":      edit("private_key", "-----BEGIN PRIVATE KEY-----\nc2VjcmV0LW1hdGVyaWFs\n-----END PRIVATE KEY-----\n"),
		"bad project":      edit("project_id", "../../x"),
	}
	for name, b := range bad {
		_, err := fcm.ParseServiceAccount(b)
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
		if strings.Contains(err.Error(), "c2VjcmV0") || strings.Contains(err.Error(), pk[40:80]) {
			t.Fatalf("%s: error echoes key material: %v", name, err)
		}
	}
}

func TestValidation(t *testing.T) {
	for _, s := range []string{"ai.ligus.app", "com.example.ligus.lab", "a.b"} {
		if !fcm.ValidApp(s) {
			t.Fatalf("app %q refused", s)
		}
	}
	for _, s := range []string{"", "ligus", ".a.b", "a..b", "1a.b", "a.b/c", "a.b c", strings.Repeat("a.", 200) + "b"} {
		if fcm.ValidApp(s) {
			t.Fatalf("app %q accepted", s)
		}
	}
	for _, s := range []string{"", "a b", "a\nb", "é", strings.Repeat("a", 4097)} {
		if fcm.ValidToken(s) {
			t.Fatalf("token %q accepted", s)
		}
	}
	if !fcm.ValidToken(strings.Repeat("a", 4096)) || !fcm.ValidToken(regTok) {
		t.Fatal("valid tokens refused")
	}
	for _, s := range []string{"ligus-test-1", "abcdef"} {
		if !fcm.ValidProjectID(s) {
			t.Fatalf("project %q refused", s)
		}
	}
	for _, s := range []string{"", "abc", "Ligus-test", "a/b/cdef", "ligus-test-", strings.Repeat("a", 31)} {
		if fcm.ValidProjectID(s) {
			t.Fatalf("project %q accepted", s)
		}
	}
}

func TestPayloadLimits(t *testing.T) {
	m := msg()
	m.Ciphertext = nil
	if _, err := fcm.BuildPayload(m); err == nil {
		t.Fatal("empty ciphertext accepted")
	}
	m = msg()
	m.Ciphertext = make([]byte, 2048) // the relay's cap: fits
	if _, err := fcm.BuildPayload(m); err != nil {
		t.Fatal(err)
	}
	m.Ciphertext = make([]byte, 3100)
	if _, err := fcm.BuildPayload(m); err == nil {
		t.Fatal("over FCM's 4 KB data limit accepted")
	}
}

func TestClientFormattingHidesAccessToken(t *testing.T) {
	c, f, _ := setup(t)
	if _, err := c.Send(context.Background(), msg()); err != nil {
		t.Fatal(err)
	}
	f.Mu.Lock()
	bearer := strings.TrimPrefix(f.Headers[0].Get("authorization"), "Bearer ")
	f.Mu.Unlock()
	for _, s := range []string{fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprintf("%+v", c.Account), fmt.Sprintf("%#v", c.Account)} {
		if strings.Contains(s, bearer) || strings.Contains(s, "PRIVATE") || strings.Contains(s, "ya29") {
			t.Fatalf("formatting leaks a secret: %s", s)
		}
	}
}

func TestNotConfigured(t *testing.T) {
	if _, err := (&fcm.Client{}).Send(context.Background(), msg()); err != fcm.ErrNotConfigured {
		t.Fatalf("got %v", err)
	}
}
