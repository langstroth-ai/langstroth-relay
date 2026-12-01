package relay

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/langstroth-ai/langstroth-relay/internal/fcm"
)

// Built-in FCM PushSender (spec §14, Android) for a relay run by someone who
// registered the Android app in their own Firebase project.
//
// FCM accepts a push only from a service account of the Firebase project the
// app build is registered in, so this is useful only to someone who builds the
// Android app with their own google-services.json. It's off unless
// configured; then GET /v1/tunnel/info lists "fcm" in pushProviders and the
// host's welcome reports "push": true. The relay only ever forwards the
// host's ciphertext, as a data-only message.
//
//	LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE  path of the service-account JSON key (owner-only: mode 0600 or 0400)
//	LANGSTROTH_RELAY_FCM_PROJECT_ID        the Firebase project id (default: the key file's project_id)
//	LANGSTROTH_RELAY_FCM_APPS              allowed Android package names, comma-separated
//
// A phone reports its package name with its token (push.app); the relay
// pushes to it only when the package is allowed (restricted_package_name
// then pins the message to that package).

// Push providers, as stored with a token and listed in pushProviders.
const (
	PushProviderAPNs = "apns"
	PushProviderFCM  = "fcm"
)

// ErrPushRateLimited is returned (wrapped) by a PushSender when the push
// service asked the relay to slow down (FCM 429). The host is acked
// rate_limited; the token is kept.
var ErrPushRateLimited = errors.New("push: the push service is rate limiting this relay")

// ErrPushProviderUnavailable is returned (wrapped) when the phone's token is
// for a push service this relay has no sender for. The host is acked
// push_failed for that phone only (push_unavailable would turn push off for
// every phone of the host); the token is kept.
var ErrPushProviderUnavailable = errors.New("push: this relay has no sender for the phone's push service")

// pushProviderLister is implemented by senders that know which providers they
// serve (GET /v1/tunnel/info "pushProviders").
type pushProviderLister interface{ PushProviders() []string }

// pushProvidersOf lists what s can deliver to. A sender that doesn't say (one
// injected by a downstream build, written when APNs was the only provider) is
// taken to be APNs.
func pushProvidersOf(s PushSender) []string {
	if s == nil {
		return []string{}
	}
	if l, ok := s.(pushProviderLister); ok {
		return l.PushProviders()
	}
	return []string{PushProviderAPNs}
}

// FCM backoff after a 429 without Retry-After: 30 s, doubling, at most 15 min.
const (
	fcmBackoffMin   = 30 * time.Second
	fcmBackoffMax   = 15 * time.Minute
	fcmRetryMax     = time.Hour
	fcmBackoffSlots = 10_000
)

type fcmBackoff struct {
	until time.Time
	next  time.Duration
}

// FCMPushSender forwards an encrypted push to FCM as a data-only message.
type FCMPushSender struct {
	Client *fcm.Client
	// Apps are the Android package names this relay pushes to.
	Apps []string
	// TTL becomes android.ttl (spec: 1 h, as APNs). Zero = 1 h.
	TTL time.Duration

	mu      sync.Mutex
	backoff map[[32]byte]fcmBackoff // by sha256(token): the token itself is never kept twice
}

// PushProviders implements pushProviderLister.
func (s *FCMPushSender) PushProviders() []string { return []string{PushProviderFCM} }

func (s *FCMPushSender) allowed(app string) bool {
	for _, a := range s.Apps {
		if a == app {
			return true
		}
	}
	return false
}

func (s *FCMPushSender) now() time.Time {
	if s.Client != nil && s.Client.Now != nil {
		return s.Client.Now()
	}
	return time.Now()
}

// backingOff reports how long the token still has to wait after a 429.
func (s *FCMPushSender) backingOff(key [32]byte, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.backoff[key]; ok && now.Before(b.until) {
		return b.until.Sub(now)
	}
	return 0
}

// rateLimited records a 429 for the token and returns the wait.
func (s *FCMPushSender) rateLimited(key [32]byte, now time.Time, retryAfter time.Duration) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backoff == nil {
		s.backoff = map[[32]byte]fcmBackoff{}
	}
	b := s.backoff[key]
	wait := b.next
	if wait < fcmBackoffMin {
		wait = fcmBackoffMin
	}
	b.next = min(2*wait, fcmBackoffMax)
	if retryAfter > 0 {
		wait = min(retryAfter, fcmRetryMax)
	}
	b.until = now.Add(wait)
	if len(s.backoff) >= fcmBackoffSlots {
		for k, v := range s.backoff {
			if !now.Before(v.until) {
				delete(s.backoff, k)
			}
		}
		if len(s.backoff) >= fcmBackoffSlots {
			return wait // full of live entries: don't grow; FCM will 429 again
		}
	}
	s.backoff[key] = b
	return wait
}

func (s *FCMPushSender) clearBackoff(key [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.backoff, key)
}

// Send implements PushSender.
func (s *FCMPushSender) Send(ctx context.Context, hostID, pid string, tok PushToken, ct []byte, prio, collapse string) error {
	_, err := s.SendDetailed(ctx, hostID, pid, tok, ct, prio, collapse)
	return err
}

// SendDetailed implements DetailedPushSender.
func (s *FCMPushSender) SendDetailed(ctx context.Context, hostID, pid string, tok PushToken, ct []byte, prio, collapse string) (PushOutcome, error) {
	out := PushOutcome{Service: PushProviderFCM, Topic: tok.App}
	if tok.ProviderName() != PushProviderFCM {
		out.Service = tok.ProviderName()
		out.Reason = "this relay has no " + tok.ProviderName() + " sender"
		return out, fmt.Errorf("%w: %s", ErrPushProviderUnavailable, tok.ProviderName())
	}
	if !s.allowed(tok.App) {
		out.Reason = "app not allowed on this relay (add it to LANGSTROTH_RELAY_FCM_APPS)"
		return out, fmt.Errorf("%w: %s", ErrPushTopicNotAllowed, tok.App)
	}
	key := sha256.Sum256([]byte(tok.Token))
	now := s.now()
	if wait := s.backingOff(key, now); wait > 0 {
		out.Reason = fmt.Sprintf("backing off after FCM 429 (%d s left)", int(wait.Round(time.Second)/time.Second))
		return out, fmt.Errorf("%w (backing off)", ErrPushRateLimited)
	}
	ttl := s.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	res, err := s.Client.Send(ctx, fcm.Message{
		Token: tok.Token, App: tok.App, HostID: hostID, PID: pid,
		Ciphertext: ct, Collapse: collapse, High: prio == "high", TTL: ttl,
	})
	if err != nil {
		// fcm errors never carry the token, the key or the access token.
		out.Reason = err.Error()
		return out, fmt.Errorf("fcm: %w", err)
	}
	out.Status, out.Reason, out.ID = res.Status, res.Reason(), res.ID
	switch {
	case res.OK():
		s.clearBackoff(key)
		return out, nil
	case res.TokenGone():
		s.clearBackoff(key)
		return out, fmt.Errorf("%w (%d %s)", ErrPushTokenGone, res.Status, res.Reason())
	case res.RateLimited():
		wait := s.rateLimited(key, now, res.RetryAfter)
		out.Reason = strings.TrimSpace(res.Reason() + fmt.Sprintf(" (backing off %d s)", int(wait/time.Second)))
		return out, fmt.Errorf("%w (%d %s)", ErrPushRateLimited, res.Status, res.Reason())
	default:
		return out, fmt.Errorf("fcm: %d %s", res.Status, res.Reason())
	}
}

// FCMPushSenderFromEnv builds the built-in sender from LANGSTROTH_RELAY_FCM_*.
// It returns (nil, nil) when none of them is set, and an error when the
// configuration is incomplete, the key file is readable by others, or it
// doesn't parse (push to Android then stays off).
func FCMPushSenderFromEnv() (*FCMPushSender, error) {
	return fcmPushSenderFrom(getenv)
}

func fcmPushSenderFrom(getenv func(string) string) (*FCMPushSender, error) {
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	file, project, list := get("LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE"), get("LANGSTROTH_RELAY_FCM_PROJECT_ID"), get("LANGSTROTH_RELAY_FCM_APPS")
	if file == "" && project == "" && list == "" {
		return nil, nil
	}
	var apps []string
	for _, a := range strings.Split(list, ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		if !fcm.ValidApp(a) {
			return nil, fmt.Errorf("LANGSTROTH_RELAY_FCM_APPS: %q is not an Android package name", a)
		}
		dup := false
		for _, have := range apps {
			dup = dup || have == a
		}
		if !dup {
			apps = append(apps, a)
		}
	}
	var missing []string
	if file == "" {
		missing = append(missing, "LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE")
	}
	if len(apps) == 0 {
		missing = append(missing, "LANGSTROTH_RELAY_FCM_APPS")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("FCM push is partly configured; missing %s", strings.Join(missing, ", "))
	}
	if project != "" && !fcm.ValidProjectID(project) {
		return nil, fmt.Errorf("LANGSTROTH_RELAY_FCM_PROJECT_ID=%q is not a Firebase project id", project)
	}
	b, err := readOwnerOnlyFile(file)
	if err != nil {
		return nil, fmt.Errorf("LANGSTROTH_RELAY_FCM_CREDENTIALS_FILE: %w", err)
	}
	sa, err := fcm.ParseServiceAccount(b)
	clear(b)
	if err != nil {
		return nil, err // never quotes the file
	}
	if project == "" {
		project = sa.ProjectID
	}
	if project == "" {
		return nil, errors.New("FCM push: set LANGSTROTH_RELAY_FCM_PROJECT_ID (the key file names no project_id)")
	}
	return &FCMPushSender{Client: fcm.New(project, sa), Apps: apps}, nil
}

// readOwnerOnlyFile reads a credentials file, refusing one that others can
// read or anyone but its owner can write. Group read is allowed for
// Kubernetes, where fsGroup turns a 0400 Secret file into 0440.
func readOwnerOnlyFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o027 != 0 {
		return nil, fmt.Errorf("%s is readable by others or writable by group/others (mode %04o); chmod 600 it", path, fi.Mode().Perm())
	}
	if fi.Size() > 64<<10 {
		return nil, fmt.Errorf("%s is larger than a service-account key", path)
	}
	return os.ReadFile(path)
}

// PushDispatcher sends each push through the sender for the token's
// provider. The built-in configuration uses it when both APNs and FCM are
// set.
type PushDispatcher struct {
	APNs *APNsPushSender
	FCM  *FCMPushSender
}

// PushProviders implements pushProviderLister.
func (d *PushDispatcher) PushProviders() []string {
	p := []string{}
	if d.APNs != nil {
		p = append(p, PushProviderAPNs)
	}
	if d.FCM != nil {
		p = append(p, PushProviderFCM)
	}
	return p
}

// Send implements PushSender.
func (d *PushDispatcher) Send(ctx context.Context, hostID, pid string, tok PushToken, ct []byte, prio, collapse string) error {
	_, err := d.SendDetailed(ctx, hostID, pid, tok, ct, prio, collapse)
	return err
}

// SendDetailed implements DetailedPushSender.
func (d *PushDispatcher) SendDetailed(ctx context.Context, hostID, pid string, tok PushToken, ct []byte, prio, collapse string) (PushOutcome, error) {
	switch p := tok.ProviderName(); {
	case p == PushProviderAPNs && d.APNs != nil:
		return d.APNs.SendDetailed(ctx, hostID, pid, tok, ct, prio, collapse)
	case p == PushProviderFCM && d.FCM != nil:
		return d.FCM.SendDetailed(ctx, hostID, pid, tok, ct, prio, collapse)
	default:
		return PushOutcome{Service: p, Reason: "this relay has no " + p + " sender"}, fmt.Errorf("%w: %s", ErrPushProviderUnavailable, p)
	}
}
