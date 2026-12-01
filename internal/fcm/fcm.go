// Package fcm sends data-only Firebase Cloud Messaging pushes through the FCM
// HTTP v1 API, authenticated with a Google service account (OAuth 2 JWT
// bearer grant).
//
// Ligus pushes are content-blind (hive-tunnel/1 §14): the message carries
// only the opaque ciphertext the user's host produced (ChaCha20-Poly1305
// under a key the host and phone derived at enrollment) and routing ids. It
// is a data message with no notification block, so Google never sees or
// shows a title and the app always decides what to display:
//
//	{"message":{"token":"<registration token>",
//	  "data":{"v":"1","hid":"<host_id>","pid":"<pid>","ct":"<b64u(nonce ‖ ciphertext)>"},
//	  "android":{"priority":"HIGH"|"NORMAL","ttl":"3600s","collapse_key":"<collapse>",
//	             "restricted_package_name":"<app>"}}}
//
// FCM only accepts a push for an app registered in the sender's Firebase
// project, so a relay can push only to builds of the app its operator
// registered in their own project.
//
// Egress is fixed: the client only ever talks to Google's FCM endpoint and
// Google's OAuth token endpoint (a credentials file naming any other
// token_uri is refused), never follows redirects, and never logs or returns
// the private key, the signed assertion or the access token.
package fcm

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Google endpoints. Both are fixed; tests override them on the Client.
const (
	Endpoint = "https://fcm.googleapis.com"
	TokenURL = "https://oauth2.googleapis.com/token"
	Scope    = "https://www.googleapis.com/auth/firebase.messaging"
)

// MaxDataBytes is FCM's limit for a data message's keys and values together.
const MaxDataBytes = 4096

// MaxTokenLen bounds a registration token (FCM's are about 160 characters).
const MaxTokenLen = 4096

// assertionLifetime is the OAuth JWT's lifetime (Google's maximum).
const assertionLifetime = time.Hour

// refreshMargin renews the access token this long before it expires.
const refreshMargin = 5 * time.Minute

var b64 = base64.RawURLEncoding

// projectIDRe is Google's project id syntax (6–30 characters).
var projectIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// ValidProjectID reports whether s is a Google Cloud project id.
func ValidProjectID(s string) bool { return projectIDRe.MatchString(s) }

// packageRe is an Android application id: two or more dot-separated
// segments, each starting with a letter.
var packageRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)

// ValidApp reports whether s is an Android package name.
func ValidApp(s string) bool { return len(s) <= 255 && packageRe.MatchString(s) }

// ValidToken reports whether s can be an FCM registration token: 1–4096
// printable ASCII characters, no spaces.
func ValidToken(s string) bool {
	if len(s) == 0 || len(s) > MaxTokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// ServiceAccount is the part of a Google service-account key file the
// client needs. It is never marshalled or printed.
type ServiceAccount struct {
	ProjectID    string
	ClientEmail  string
	PrivateKeyID string
	Key          *rsa.PrivateKey
}

// String keeps the key out of any %v.
func (s *ServiceAccount) String() string {
	if s == nil {
		return "<nil>"
	}
	return "service account " + s.ClientEmail
}

// GoString keeps the key out of %#v.
func (s *ServiceAccount) GoString() string { return s.String() }

// ParseServiceAccount reads a service-account JSON key file. Errors never
// quote the file's contents.
func ParseServiceAccount(b []byte) (*ServiceAccount, error) {
	var f struct {
		Type         string `json:"type"`
		ProjectID    string `json:"project_id"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
		ClientEmail  string `json:"client_email"`
		TokenURI     string `json:"token_uri"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, errors.New("fcm: the credentials file is not JSON")
	}
	if f.Type != "service_account" {
		return nil, errors.New(`fcm: the credentials file is not a service-account key ("type" must be "service_account")`)
	}
	if f.ClientEmail == "" || !strings.Contains(f.ClientEmail, "@") || len(f.ClientEmail) > 320 ||
		strings.ContainsAny(f.ClientEmail, " \t\r\n\"") {
		return nil, errors.New("fcm: the credentials file has no usable client_email")
	}
	// The signed assertion goes to token_uri: only Google's endpoint is
	// accepted, so an edited file can't send it somewhere else.
	if f.TokenURI != "" && f.TokenURI != TokenURL {
		return nil, fmt.Errorf("fcm: the credentials file's token_uri is not %s", TokenURL)
	}
	if f.ProjectID != "" && !ValidProjectID(f.ProjectID) {
		return nil, errors.New("fcm: the credentials file's project_id is not a project id")
	}
	if len(f.PrivateKeyID) > 128 || strings.ContainsAny(f.PrivateKeyID, " \t\r\n\"") {
		return nil, errors.New("fcm: the credentials file's private_key_id is malformed")
	}
	key, err := parseRSAKey([]byte(f.PrivateKey))
	if err != nil {
		return nil, err
	}
	return &ServiceAccount{ProjectID: f.ProjectID, ClientEmail: f.ClientEmail, PrivateKeyID: f.PrivateKeyID, Key: key}, nil
}

func parseRSAKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("fcm: the credentials file's private_key is not a PEM key")
	}
	var k any
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if k, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return nil, errors.New("fcm: the credentials file's private_key doesn't parse")
		}
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok || rk.N.BitLen() < 2048 {
		return nil, errors.New("fcm: the credentials file's private_key is not an RSA key of 2048 bits or more")
	}
	return rk, nil
}

// Message is one push to one device.
type Message struct {
	Token      string        // FCM registration token
	App        string        // Android package name: restricted_package_name
	HostID     string        // spec host_id, so the app picks the right push key
	PID        string        // spec pid
	Ciphertext []byte        // opaque E2E payload from the host: nonce ‖ AEAD ciphertext
	Collapse   string        // optional collapse_key (opaque, host-chosen)
	High       bool          // HIGH priority; NORMAL otherwise
	TTL        time.Duration // zero = 1 h
}

// Result is FCM's answer. It never holds the registration token.
type Result struct {
	Status     int           // HTTP status
	GRPCStatus string        // error.status, e.g. NOT_FOUND, RESOURCE_EXHAUSTED
	ErrorCode  string        // FcmError errorCode, e.g. UNREGISTERED, QUOTA_EXCEEDED
	ID         string        // the message name on success
	RetryAfter time.Duration // from a Retry-After header; 0 = none
}

// OK reports a 200.
func (r Result) OK() bool { return r.Status == http.StatusOK }

// TokenGone reports that the registration token should be forgotten: FCM
// calls it UNREGISTERED (HTTP 404: the app was uninstalled, or the token
// expired). A 404 without that code is not enough: a wrong project id
// answers 404 too, and must not wipe every phone's token.
func (r Result) TokenGone() bool { return r.ErrorCode == "UNREGISTERED" }

// RateLimited reports a quota refusal (429 / RESOURCE_EXHAUSTED /
// QUOTA_EXCEEDED): back off before sending to this token again.
func (r Result) RateLimited() bool {
	return r.Status == http.StatusTooManyRequests || r.ErrorCode == "QUOTA_EXCEEDED" || r.GRPCStatus == "RESOURCE_EXHAUSTED"
}

// Reason is a short description for logs: the error code, else the status.
func (r Result) Reason() string {
	if r.ErrorCode != "" {
		return r.ErrorCode
	}
	return r.GRPCStatus
}

// Client is an FCM HTTP v1 sender.
type Client struct {
	ProjectID string
	Account   *ServiceAccount

	HTTP     *http.Client
	Endpoint string // overrides, for tests
	TokenURL string
	Now      func() time.Time

	mu        sync.Mutex
	access    string
	accessExp time.Time
}

// String keeps the cached access token out of any %v of the client.
func (c *Client) String() string {
	if c == nil {
		return "<nil>"
	}
	return "fcm client for project " + c.ProjectID
}

// GoString keeps the access token out of %#v.
func (c *Client) GoString() string { return c.String() }

// New builds a client. It never follows redirects.
func New(projectID string, sa *ServiceAccount) *Client {
	return &Client{
		ProjectID: projectID, Account: sa,
		HTTP: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: noRedirect,
			Transport:     &http.Transport{ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 4, IdleConnTimeout: 5 * time.Minute},
		},
	}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// do sends req without following redirects, whatever c.HTTP was set to.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	hc := http.DefaultClient
	if c.HTTP != nil {
		hc = c.HTTP
	}
	cp := *hc
	cp.CheckRedirect = noRedirect
	return cp.Do(req)
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) endpoint() string {
	if c.Endpoint != "" {
		return strings.TrimRight(c.Endpoint, "/")
	}
	return Endpoint
}

func (c *Client) tokenURL() string {
	if c.TokenURL != "" {
		return c.TokenURL
	}
	return TokenURL
}

type androidConfig struct {
	Priority              string `json:"priority"`
	TTL                   string `json:"ttl"`
	CollapseKey           string `json:"collapse_key,omitempty"`
	RestrictedPackageName string `json:"restricted_package_name,omitempty"`
}

type data struct {
	V   string `json:"v"`
	HID string `json:"hid"`
	PID string `json:"pid"`
	CT  string `json:"ct"` // base64url, no padding
}

type payload struct {
	Message struct {
		Token   string        `json:"token"`
		Data    data          `json:"data"`
		Android androidConfig `json:"android"`
	} `json:"message"`
}

// BuildPayload returns the JSON body for m: a data-only message (no
// notification block).
func BuildPayload(m Message) ([]byte, error) {
	if len(m.Ciphertext) == 0 {
		return nil, errors.New("fcm: empty ciphertext")
	}
	if !ValidToken(m.Token) {
		return nil, errors.New("fcm: malformed registration token")
	}
	ttl := m.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	var p payload
	p.Message.Token = m.Token
	p.Message.Data = data{V: "1", HID: m.HostID, PID: m.PID, CT: b64.EncodeToString(m.Ciphertext)}
	if n := len("v") + 1 + len("hid") + len(m.HostID) + len("pid") + len(m.PID) + len("ct") + len(p.Message.Data.CT); n > MaxDataBytes {
		return nil, fmt.Errorf("fcm: data %d bytes exceeds %d", n, MaxDataBytes)
	}
	p.Message.Android = androidConfig{Priority: "NORMAL", TTL: strconv.FormatInt(int64(ttl/time.Second), 10) + "s",
		CollapseKey: m.Collapse, RestrictedPackageName: m.App}
	if m.High {
		p.Message.Android.Priority = "HIGH"
	}
	return json.Marshal(p)
}

// ErrNotConfigured is returned by Send on a client without a project or key.
var ErrNotConfigured = errors.New("fcm: not configured")

// Send delivers one message. A 401 is retried once with a fresh access
// token. A transport or OAuth error is returned as err (never quoting a
// secret or the registration token); an FCM rejection is a Result with
// !OK().
func (c *Client) Send(ctx context.Context, m Message) (Result, error) {
	if c.Account == nil || c.Account.Key == nil || !ValidProjectID(c.ProjectID) {
		return Result{}, ErrNotConfigured
	}
	body, err := BuildPayload(m)
	if err != nil {
		return Result{}, err
	}
	res, err := c.send(ctx, body, false)
	if err == nil && res.Status == http.StatusUnauthorized {
		res, err = c.send(ctx, body, true)
	}
	return res, err
}

func (c *Client) send(ctx context.Context, body []byte, fresh bool) (Result, error) {
	tok, err := c.accessToken(ctx, fresh)
	if err != nil {
		return Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.endpoint()+"/v1/projects/"+c.ProjectID+"/messages:send", bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("authorization", "Bearer "+tok)
	req.Header.Set("content-type", "application/json; charset=utf-8")
	resp, err := c.do(req)
	if err != nil {
		return Result{}, transportErr(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	res := Result{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("retry-after"), c.now())}
	if resp.StatusCode == http.StatusOK {
		var ok struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(b, &ok)
		res.ID = clean(ok.Name, 200)
		return res, nil
	}
	// The error's "message" is free text from Google; only the
	// machine-readable status and errorCode are kept.
	var e struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				Type      string `json:"@type"`
				ErrorCode string `json:"errorCode"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	res.GRPCStatus = clean(e.Error.Status, 64)
	for _, d := range e.Error.Details {
		if strings.HasSuffix(d.Type, "google.firebase.fcm.v1.FcmError") && d.ErrorCode != "" {
			res.ErrorCode = clean(d.ErrorCode, 64)
			break
		}
	}
	return res, nil
}

// clean keeps s only if it is a short identifier-like string.
func clean(s string, max int) string {
	if len(s) > max {
		return ""
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !(ch == '_' || ch == '-' || ch == '/' || ch == ':' || ch == '.' ||
			(ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
			return ""
		}
	}
	return s
}

// transportErr keeps only the underlying cause of a *url.Error (its text
// carries the request URL).
func transportErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("unreachable: %w", err)
}

// retryAfter parses a Retry-After header (seconds or an HTTP date).
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return 0
		}
		if n > 86400 {
			n = 86400
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// accessToken returns a cached OAuth access token, fetching a new one when
// it is near expiry or when forced (after FCM answered 401).
func (c *Client) accessToken(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !force && c.access != "" && now.Before(c.accessExp.Add(-refreshMargin)) {
		return c.access, nil
	}
	assertion, err := c.assertion(now)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	resp, err := c.do(req)
	if err != nil {
		return "", fmt.Errorf("fcm: OAuth token request: %w", transportErr(err))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var r struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
	}
	_ = json.Unmarshal(b, &r)
	if resp.StatusCode != http.StatusOK || r.AccessToken == "" {
		// Only Google's error code (e.g. invalid_grant), never the body.
		return "", fmt.Errorf("fcm: OAuth token request: %d %s", resp.StatusCode, clean(r.Error, 64))
	}
	if r.ExpiresIn <= 0 || r.ExpiresIn > 86400 {
		r.ExpiresIn = 3600
	}
	c.access, c.accessExp = r.AccessToken, now.Add(time.Duration(r.ExpiresIn)*time.Second)
	return c.access, nil
}

// assertion mints the RS256 JWT for the OAuth 2 JWT bearer grant (RFC 7523):
// {"alg":"RS256","typ":"JWT","kid":private_key_id}.
// {"iss":client_email,"scope":firebase.messaging,"aud":token endpoint,"iat","exp"}.
func (c *Client) assertion(now time.Time) (string, error) {
	h := map[string]string{"alg": "RS256", "typ": "JWT"}
	if c.Account.PrivateKeyID != "" {
		h["kid"] = c.Account.PrivateKeyID
	}
	hb, err := json.Marshal(h)
	if err != nil {
		return "", err
	}
	cb, err := json.Marshal(map[string]any{
		"iss": c.Account.ClientEmail, "scope": Scope, "aud": c.tokenURL(),
		"iat": now.Unix(), "exp": now.Add(assertionLifetime).Unix(),
	})
	if err != nil {
		return "", err
	}
	signing := b64.EncodeToString(hb) + "." + b64.EncodeToString(cb)
	d := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.Account.Key, crypto.SHA256, d[:])
	if err != nil {
		return "", errors.New("fcm: signing the OAuth assertion failed")
	}
	return signing + "." + b64.EncodeToString(sig), nil
}
