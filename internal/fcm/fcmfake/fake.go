// Package fcmfake is an in-process stand-in for Google's OAuth token
// endpoint and the FCM HTTP v1 send endpoint, for tests. It never talks to
// Google. It checks what the real services check that matters here (the
// assertion's RS256 signature, issuer, scope and audience; the bearer
// token; the project) and records every message it accepts.
package fcmfake

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Reply is a scripted answer to a send.
type Reply struct {
	Status     int    // HTTP status; 0 = 200
	GRPCStatus string // error.status
	ErrorCode  string // FcmError errorCode
	RetryAfter string // Retry-After header value
}

// Server is the fake. Lock Mu to read the recorded fields while it runs.
type Server struct {
	*httptest.Server

	ProjectID   string
	ClientEmail string
	Pub         *rsa.PublicKey

	Mu         sync.Mutex
	Messages   []map[string]any // decoded bodies of accepted sends
	Raw        [][]byte         // raw bodies, as received
	Headers    []http.Header
	TokenCalls int
	Replies    []Reply // consumed one per send; empty = 200
	ExpiresIn  int     // expires_in for issued access tokens; 0 = 3600
	issued     map[string]bool
}

// New starts a fake for projectID that trusts the service account (email,
// public key). Close it when done.
func New(projectID, clientEmail string, pub *rsa.PublicKey) *Server {
	s := &Server{ProjectID: projectID, ClientEmail: clientEmail, Pub: pub, issued: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", s.token)
	mux.HandleFunc("POST /v1/projects/{project}/messages:send", s.send)
	s.Server = httptest.NewUnstartedServer(mux)
	s.Server.EnableHTTP2 = true
	s.Server.StartTLS()
	return s
}

// TokenURL is the fake OAuth endpoint (the assertion's expected audience).
func (s *Server) TokenURL() string { return s.URL + "/token" }

// RevokeAccessTokens makes every issued access token invalid (FCM then
// answers 401, as for an expired token).
func (s *Server) RevokeAccessTokens() {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.issued = map[string]bool{}
}

// Script queues replies for the next sends.
func (s *Server) Script(r ...Reply) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Replies = append(s.Replies, r...)
}

func gerr(w http.ResponseWriter, status int, grpc, code string) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{"code": status, "message": "fake: " + grpc, "status": grpc}
	if code != "" {
		body["details"] = []any{map[string]any{"@type": "type.googleapis.com/google.firebase.fcm.v1.FcmError", "errorCode": code}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": body})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	s.TokenCalls++
	s.Mu.Unlock()
	if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
		return
	}
	if err := s.verifyAssertion(r.PostForm.Get("assertion")); err != nil {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"fake: ` + err.Error() + `"}`))
		return
	}
	var nb [16]byte
	_, _ = rand.Read(nb[:])
	tok := "ya29.fake-" + base64.RawURLEncoding.EncodeToString(nb[:])
	s.Mu.Lock()
	s.issued[tok] = true
	exp := s.ExpiresIn
	s.Mu.Unlock()
	if exp == 0 {
		exp = 3600
	}
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "expires_in": exp, "token_type": "Bearer"})
}

func (s *Server) verifyAssertion(a string) error {
	parts := strings.Split(a, ".")
	if len(parts) != 3 {
		return fmt.Errorf("not a JWT")
	}
	b64 := base64.RawURLEncoding
	hb, err1 := b64.DecodeString(parts[0])
	cb, err2 := b64.DecodeString(parts[1])
	sig, err3 := b64.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return fmt.Errorf("bad encoding")
	}
	var h struct {
		Alg string `json:"alg"`
	}
	var c struct {
		Iss   string `json:"iss"`
		Scope string `json:"scope"`
		Aud   string `json:"aud"`
		Iat   int64  `json:"iat"`
		Exp   int64  `json:"exp"`
	}
	if json.Unmarshal(hb, &h) != nil || json.Unmarshal(cb, &c) != nil || h.Alg != "RS256" {
		return fmt.Errorf("bad header or claims")
	}
	d := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(s.Pub, crypto.SHA256, d[:], sig) != nil {
		return fmt.Errorf("bad signature")
	}
	now := time.Now().Unix()
	switch {
	case c.Iss != s.ClientEmail:
		return fmt.Errorf("wrong issuer")
	case c.Scope != "https://www.googleapis.com/auth/firebase.messaging":
		return fmt.Errorf("wrong scope")
	case c.Aud != s.TokenURL():
		return fmt.Errorf("wrong audience")
	case c.Exp-c.Iat > 3600 || c.Exp < now || c.Iat > now+300:
		return fmt.Errorf("bad lifetime")
	}
	return nil
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	auth := r.Header.Get("authorization")
	s.Mu.Lock()
	ok := strings.HasPrefix(auth, "Bearer ") && s.issued[strings.TrimPrefix(auth, "Bearer ")]
	s.Mu.Unlock()
	if !ok {
		gerr(w, http.StatusUnauthorized, "UNAUTHENTICATED", "")
		return
	}
	if r.PathValue("project") != s.ProjectID {
		gerr(w, http.StatusForbidden, "PERMISSION_DENIED", "SENDER_ID_MISMATCH")
		return
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		gerr(w, http.StatusBadRequest, "INVALID_ARGUMENT", "INVALID_ARGUMENT")
		return
	}
	s.Mu.Lock()
	var rep Reply
	if len(s.Replies) > 0 {
		rep, s.Replies = s.Replies[0], s.Replies[1:]
	}
	s.Raw = append(s.Raw, b)
	s.Headers = append(s.Headers, r.Header.Clone())
	if rep.Status == 0 || rep.Status == http.StatusOK {
		s.Messages = append(s.Messages, m)
	}
	n := len(s.Raw)
	s.Mu.Unlock()
	if rep.RetryAfter != "" {
		w.Header().Set("retry-after", rep.RetryAfter)
	}
	if rep.Status != 0 && rep.Status != http.StatusOK {
		gerr(w, rep.Status, rep.GRPCStatus, rep.ErrorCode)
		return
	}
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": "projects/" + s.ProjectID + "/messages/0:" + strconv.Itoa(n)})
}

// NewServiceAccount generates a throwaway service-account key file for
// tests: the JSON bytes, and the public key a fake should trust.
func NewServiceAccount(projectID, clientEmail string) ([]byte, *rsa.PublicKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	b, err := json.Marshal(map[string]string{
		"type": "service_account", "project_id": projectID, "private_key_id": "0123456789abcdef",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email": clientEmail, "client_id": "1",
		"auth_uri": "https://accounts.google.com/o/oauth2/auth", "token_uri": "https://oauth2.googleapis.com/token",
	})
	return b, &key.PublicKey, err
}
