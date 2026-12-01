package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/langstroth-ai/langstroth-relay/internal/relay"
)

// Operator subcommands. The serving relay only ever *verifies* tokens (with the
// public key); these mint them and live on the issuer backend. Keep the
// private key off the relay host entirely — only the public key ships to it as
// LANGSTROTH_RELAY_TOKEN_PUBKEY.

// cmdKeygen prints a fresh Ed25519 issuer keypair (32-byte seed as hex, matching
// the format `issue --key` and LANGSTROTH_RELAY_TOKEN_PUBKEY expect).
func cmdKeygen() error {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	seed := priv.Seed()
	pub := priv.Public().(ed25519.PublicKey)
	fmt.Println("# Ed25519 issuer keypair")
	fmt.Printf("private_key=%s   # SECRET — keep on the issuer only (never on the relay)\n", hex.EncodeToString(seed))
	fmt.Printf("public_key=%s    # set as LANGSTROTH_RELAY_TOKEN_PUBKEY on the relay\n", hex.EncodeToString(pub))
	return nil
}

// cmdIssue signs an access token for a user or device.
func cmdIssue(args []string) error {
	var (
		keyHex  string
		claims        = relay.TokenClaims{Caps: []string{}}
		expDays int64 = -1
	)
	args = relay.SplitFlagValues(args)
	for i := 0; i < len(args); i++ {
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch args[i] {
		case "--key":
			keyHex = next()
		case "--sub":
			claims.Sub = next()
		case "--plan":
			claims.Plan = next()
		case "--exp-days":
			expDays, _ = strconv.ParseInt(next(), 10, 64)
		case "--max-members":
			if n, err := strconv.ParseUint(next(), 10, 32); err == nil {
				v := uint32(n)
				claims.MaxMembers = &v
			}
		case "--retention-days":
			if n, err := strconv.ParseUint(next(), 10, 32); err == nil {
				v := uint32(n)
				claims.RetentionDays = &v
			}
		case "--turn":
			claims.Turn = true
		case "--cap":
			claims.Caps = append(claims.Caps, next())
		case "--workspace":
			claims.Workspaces = append(claims.Workspaces, next())
		case "--tenant":
			claims.Tid = next()
		default:
			return relay.UsageErrorf("unknown flag %s", args[i])
		}
	}

	priv, ok := relay.ParseSigningKey(keyHex)
	if !ok {
		return relay.UsageErrorf("--key must be a 64-char hex Ed25519 seed (from `keygen`)")
	}
	if strings.TrimSpace(claims.Sub) == "" {
		return relay.UsageErrorf("--sub <account-or-org-id> is required")
	}
	if expDays >= 0 {
		claims.Exp = uint64(time.Now().Unix()) + uint64(expDays)*86_400
	}
	fmt.Println(relay.IssueToken(priv, claims))
	return nil
}

// cmdBootstrapAgent prints the steps that stand up a headless Ligus worker on
// a remote box. It mints the worker's relay access token and, with
// --admin-sub, best-effort adds it to the relay roster. The workspace itself
// is joined the way Ligus 0.5 joins every box: a box admission (ligus admit
// request, an Admin approves with a passkey, ligus admit redeem), never an
// invite, so no workspace key is printed. The issuer private key stays here;
// only the minted token leaves.
func cmdBootstrapAgent(args []string) error {
	var keyHex, relayURL, room, wsKey, sub, adminSub, label string
	role := "contributor"
	var expDays int64 = 365
	args = relay.SplitFlagValues(args)
	for i := 0; i < len(args); i++ {
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch args[i] {
		case "--key":
			keyHex = next()
		case "--relay":
			relayURL = next()
		case "--room":
			room = next()
		case "--ws-key":
			next()
			wsKey = "set"
		case "--sub":
			sub = next()
		case "--admin-sub":
			adminSub = next()
		case "--role":
			role = next()
		case "--label":
			label = next()
		case "--exp-days":
			expDays, _ = strconv.ParseInt(next(), 10, 64)
		default:
			return relay.UsageErrorf("unknown flag %s", args[i])
		}
	}
	priv, ok := relay.ParseSigningKey(keyHex)
	if !ok {
		return relay.UsageErrorf("--key must be a 64-char hex Ed25519 seed (from `keygen`)")
	}
	if relayURL == "" || room == "" || sub == "" {
		return relay.UsageErrorf("--relay, --room, and --sub are required")
	}
	if wsKey != "" {
		return relay.UsageErrorf("--ws-key is no longer taken: a worker gets the workspace key from its box admission (ligus admit request, then ligus admit redeem), never from a command line")
	}
	if label == "" {
		label = strings.NewReplacer(":", "-", "/", "-").Replace(sub)
	}
	now := time.Now().Unix()
	relayURL = strings.TrimRight(relayURL, "/")

	// Best-effort: enroll the agent in the roster via a transient admin token.
	enrolled := false
	if adminSub != "" {
		adminTok := relay.IssueToken(priv, relay.TokenClaims{Sub: adminSub, Exp: uint64(now) + 3600})
		body, _ := json.Marshal(map[string]string{"account": sub, "login": "", "role": role})
		req, _ := http.NewRequest(http.MethodPost, relayURL+"/v1/workspaces/"+room+"/members", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			enrolled = resp.StatusCode == http.StatusOK
		}
	}

	// Mint the agent's identity token.
	claims := relay.TokenClaims{Sub: sub, Plan: "agent", Caps: []string{}}
	if expDays >= 0 {
		claims.Exp = uint64(now) + uint64(expDays)*86_400
	}
	tok := relay.IssueToken(priv, claims)

	// The steps the developer runs on the remote box. The token goes into an
	// owner-only file the worker reads (LIGUS_RELAY_ACCESS_TOKEN_FILE), not
	// onto a command line.
	fmt.Println("# Run on the remote agent box (macOS or Linux):")
	fmt.Println("brew install langstroth-ai/ligus/ligus")
	fmt.Println("export LIGUS_DATA_DIR=~/.ligus-worker")
	fmt.Println("mkdir -p ~/.config/ligus && (umask 077 && cat > ~/.config/ligus/relay-access-token <<'EOF'")
	fmt.Println(tok)
	fmt.Println("EOF")
	fmt.Println(")")
	fmt.Println("export LIGUS_RELAY_ACCESS_TOKEN_FILE=~/.config/ligus/relay-access-token")
	fmt.Println("ligus doctor --require-confined   # agents run sandboxed here")
	fmt.Printf("ligus admit request --label %s   # or --to ligusaddr1:... from an Admin (ligus admit address)\n", label)
	fmt.Println("# An Admin approves it with a passkey (desktop: workspace menu > Admit a box...), then:")
	fmt.Println("ligus admit redeem ligusadmit1:...   # not needed with --to")
	fmt.Printf("ligus worker --label %s\n", label)
	fmt.Fprintf(os.Stderr, "\n# The box joins %s only through its admission; the relay URL comes with it (%s).\n", room, relayURL)

	switch {
	case adminSub != "" && enrolled:
		fmt.Fprintf(os.Stderr, "\n# Enrolled %s as %s in %s.\n", sub, role, room)
	case adminSub != "":
		fmt.Fprintf(os.Stderr, "\n# NOTE: roster enrollment failed — is --admin-sub an owner/admin and the workspace claimed? Add %s via the People pane, or add it after the box is admitted.\n", sub)
	default:
		fmt.Fprintf(os.Stderr, "\n# NOTE: pass --admin-sub <owner-id> to auto-enroll, or add %s via the People pane. Without roster membership, writes to a claimed workspace are refused.\n", sub)
	}
	return nil
}
