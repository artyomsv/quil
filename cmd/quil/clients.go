package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"

	"github.com/artyomsv/quil/internal/clientauth"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
)

// tokenRequestTimeout bounds a wait for the daemon's answer. An older daemon
// has no handler and, for a conn that never said hello, answers nothing. A
// var so TestTokenRequest_OldDaemonTimesOut runs the real path quickly.
var tokenRequestTimeout = 5 * time.Second

var errDaemonDidNotAnswer = errors.New("the daemon did not answer — it may be older than this quil; restart it with `quil daemon restart`")

var errDaemonClosedConn = errors.New("the daemon closed the connection — run `quil clients token list` to see whether it took effect")

// isTimeout reports whether err is a read deadline expiring, as opposed to
// the connection ending.
func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// tokenRequestFn is the seam the command tests stub; tokenDialFn is the one
// TestTokenRequest_OldDaemonTimesOut swaps so the real sendTokenRequest talks
// to a silent fake instead of the local daemon.
var (
	tokenRequestFn = sendTokenRequest
	tokenDialFn    = localClientForCommand
	// clientsStartDaemonFn is startDaemon, swapped by the auto_start test so
	// a regression records a call instead of spawning a daemon.
	clientsStartDaemonFn = startDaemon
)

func handleClients() { handleClientsArgs(os.Args) }

// handleClientsArgs dispatches `quil clients token create|list|revoke`.
// Refused under --remote and --connect, like `quil daemon`: token management
// is local-socket only.
func handleClientsArgs(args []string) {
	if remoteMode() {
		fmt.Fprintf(os.Stderr, "quil clients: not available with --remote or --connect (target: %s)\n"+
			"Token management talks to the LOCAL daemon only; run it on that machine.\n", remoteDest)
		exitFn(1)
		return
	}
	if len(args) < 4 || args[2] != "token" {
		fmt.Fprintln(os.Stderr, "usage: quil clients token [create|list|revoke]")
		exitFn(1)
		return
	}
	var code int
	switch args[3] {
	case "create":
		code = runTokenCreate(args[4:], os.Stdout, os.Stderr)
	case "list":
		code = runTokenList(args[4:], os.Stdout, os.Stderr)
	case "revoke":
		code = runTokenRevoke(args[4:], os.Stdout, os.Stderr)
	default:
		fmt.Fprintf(os.Stderr, "unknown token command: %s\n", args[3])
		code = 1
	}
	exitFn(code)
}

func runTokenCreate(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("quil clients token create", flag.ContinueOnError)
	fs.SetOutput(errOut)
	name := fs.String("name", "", "token name, 1-32 characters")
	rights := fs.String("rights", string(clientauth.LevelStandard), "read-only | standard | full")
	expires := fs.String("expires", clientauth.DefaultExpiry, "<N>d or never")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := clientauth.ValidName(*name); err != nil {
		fmt.Fprintf(errOut, "--name: %v\n", err)
		return 2
	}
	if _, err := clientauth.ParseLevel(*rights); err != nil {
		fmt.Fprintf(errOut, "--rights: %v\n", err)
		return 2
	}
	if _, _, err := clientauth.ParseExpiry(*expires); err != nil {
		fmt.Fprintf(errOut, "--expires: %v\n", err)
		return 2
	}
	resp, err := tokenRequestFn(ipc.MsgTokenCreateReq, ipc.TokenCreateReqPayload{Name: *name, Rights: *rights, Expires: *expires})
	if err != nil {
		fmt.Fprintf(errOut, "quil clients token create: %v\n", err)
		return 1
	}
	var p ipc.TokenCreateRespPayload
	if err := resp.DecodePayload(&p); err != nil || p.Error != "" {
		fmt.Fprintf(errOut, "quil clients token create: %s\n", orErr(p.Error, err))
		return 1
	}
	fmt.Fprintf(out, "Created token %q (id %s, rights %s, expires %s).\n", p.Name, p.ID, p.Rights, orNever(p.Expires))
	fmt.Fprintln(out, "Store it now — it is not shown again:")
	fmt.Fprintln(out, p.Token)
	fmt.Fprintln(out, "Use it with:  QUIL_TOKEN=<token> quil --connect <addr>   (or --token-file <path>)")
	return 0
}

func runTokenList(_ []string, out, errOut io.Writer) int {
	resp, err := tokenRequestFn(ipc.MsgTokenListReq, struct{}{})
	if err != nil {
		fmt.Fprintf(errOut, "quil clients token list: %v\n", err)
		return 1
	}
	var p ipc.TokenListRespPayload
	if err := resp.DecodePayload(&p); err != nil || p.Error != "" {
		fmt.Fprintf(errOut, "quil clients token list: %s\n", orErr(p.Error, err))
		return 1
	}
	if len(p.Tokens) == 0 {
		fmt.Fprintln(out, "No tokens. Create one with: quil clients token create --name <name>")
		return 0
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tRIGHTS\tCREATED\tEXPIRES\tEXPIRED\tLAST USED")
	now := clientsNow()
	for _, tk := range p.Tokens {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", tk.ID, tk.Name, tk.Rights,
			shortTime(tk.Created), orNever(shortTime(tk.Expires)), expiredText(tk.Expires, now), orDash(shortTime(tk.LastUsed)))
	}
	tw.Flush()
	return 0
}

func runTokenRevoke(args []string, out, errOut io.Writer) int {
	if len(args) != 1 || args[0] == "" {
		fmt.Fprintln(errOut, "usage: quil clients token revoke <id|name>")
		return 2
	}
	resp, err := tokenRequestFn(ipc.MsgTokenRevokeReq, ipc.TokenRevokeReqPayload{Target: args[0]})
	if err != nil {
		fmt.Fprintf(errOut, "quil clients token revoke: %v\n", err)
		return 1
	}
	var p ipc.TokenRevokeRespPayload
	if err := resp.DecodePayload(&p); err != nil || p.Error != "" {
		fmt.Fprintf(errOut, "quil clients token revoke: %s\n", orErr(p.Error, err))
		return 1
	}
	fmt.Fprintf(out, "Revoked %s (%s); closed %d connection(s).\n", p.ID, p.Name, p.Closed)
	return 0
}

// notRunError marks a failure after which the daemon certainly did nothing: it
// was never reached, or it refused the request.
type notRunError struct{ error }

func (e notRunError) Unwrap() error { return e.error }

func sendTokenRequest(msgType string, payload any) (*ipc.Message, error) {
	return requestDaemon(msgType, payload, tokenRequestTimeout)
}

// requestDaemon talks to the LOCAL daemon (auto-started like the TUI does).
func requestDaemon(msgType string, payload any, timeout time.Duration) (*ipc.Message, error) {
	client, err := tokenDialFn()
	if err != nil {
		return nil, notRunError{err}
	}
	defer client.Close()
	msg, err := ipc.NewMessage(msgType, payload)
	if err != nil {
		return nil, err
	}
	msg.ID = "clients-" + uuid.NewString()
	if err := client.Send(msg); err != nil {
		return nil, err
	}
	resp, err := client.ReceiveByID(msg.ID, timeout)
	if err != nil {
		// Only silence suggests an older daemon. A closed connection is a
		// daemon that had the request and went away — a create or revoke may
		// already have taken effect, so say how to check rather than blaming
		// the version.
		if isTimeout(err) {
			return nil, errDaemonDidNotAnswer
		}
		return nil, errDaemonClosedConn
	}
	if resp.Type == ipc.MsgError {
		var p ipc.ErrorPayload
		_ = resp.DecodePayload(&p) // an undecodable error still refuses; the message is just empty
		return nil, notRunError{fmt.Errorf("daemon refused: %s", p.Message)}
	}
	return resp, nil
}

func localClientForCommand() (*ipc.Client, error) {
	sock := config.SocketPath()
	c, err := ipc.NewClient(sock)
	if err == nil {
		return c, nil
	}
	// [daemon] auto_start = false means no command spawns a daemon — the
	// rule the TUI and the MCP bridge already follow.
	cfg := config.Default()
	if path := config.ConfigPath(); fileExists(path) {
		if loaded, loadErr := config.Load(path); loadErr == nil {
			cfg = loaded
		}
	}
	if !cfg.Daemon.AutoStart {
		return nil, fmt.Errorf("cannot connect to daemon: %w — auto_start is off; run 'quil daemon start' first", err)
	}
	pid := clientsStartDaemonFn(true)
	if !waitForDaemonReady(sock, pid) {
		return nil, errors.New("daemon did not come up — check the daemon log (see 'quil daemon status')")
	}
	return ipc.NewClient(sock)
}

func shortTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04")
}

// clientsNow is time.Now; the seam the EXPIRED column's test sets.
var clientsNow = time.Now

// expiredText answers the EXPIRED column. An expired token is refused at login
// but stays listed until it is revoked, so the list says which ones are dead.
// Same rule as the daemon's (clientauth.Entry.ExpiredAt): expired AT the
// expiry instant. A time this client cannot read is not claimed either way.
func expiredText(expires string, now time.Time) string {
	if expires == "" {
		return "no"
	}
	t, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		return "?"
	}
	if !now.Before(t) {
		return "yes"
	}
	return "no"
}

func orNever(s string) string {
	if s == "" {
		return "never"
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func orErr(msg string, err error) string {
	if msg != "" {
		return msg
	}
	if err != nil {
		return err.Error()
	}
	return "unknown error"
}
