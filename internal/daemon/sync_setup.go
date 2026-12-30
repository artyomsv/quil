package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"runtime/debug"
	"strings"
	"time"
	"unicode"

	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/objstore"
	"github.com/artyomsv/quil/internal/syncformat"
	"github.com/artyomsv/quil/internal/syncsecret"
)

// Seams for tests: the storage, and each step of the save.
var (
	openStoreFn     = objstore.OpenS3
	backupSecretsFn = syncsecret.Backup
	saveSecretsFn   = syncsecret.Save
	mutateConfigFn  = config.Mutate
)

const (
	// syncDeadline is below the 60 s that the command waits for an answer.
	syncDeadline = 50 * time.Second
	// syncProbeDeadline leaves room, inside syncDeadline, for the 15 s that
	// Probe may take to remove what it wrote after its deadline has passed.
	syncProbeDeadline = syncDeadline - 15*time.Second

	// syncKeyObject shows that the storage has a recovery key, and which.
	syncKeyObject = "v1/key"
	// syncHeads is where the saved sessions are, one object for each.
	syncHeads = "v1/heads/"
	// maxSyncKeyObject is far above the size of one sealed line.
	maxSyncKeyObject = 64 << 10

	maxSyncPrefix = 200

	syncSetUpAgain  = "run `quil sync setup` again"
	syncKeyExistsAs = "this storage already has a recovery key; enter that key"
	syncKeepKey     = "the storage may now use this recovery key; keep it and run quil sync setup again"
)

// runSync runs one set-up, test or off on its own goroutine, because it waits
// for a network and a disk. One at a time for the whole daemon: two set-ups at
// once could save the keys of one beside the address of the other.
func runSync[T any](d *Daemon, conn *ipc.Conn, id, respType string, refuse func(code, text string) T, work func(context.Context) T) {
	if !d.syncBusy.CompareAndSwap(false, true) {
		respondTo(conn, id, respType, refuse(ipc.SyncCodeBusy,
			"another sync set-up, test or off is running; try again when it has finished"))
		return
	}
	go func() {
		var resp T
		func() {
			// Released before the answer, so that the next request can follow it.
			defer d.syncBusy.Store(false)
			defer func() {
				if r := recover(); r != nil {
					// The type only: the value can quote what was sent.
					log.Printf("sync: %s: panic (%T)\n%s", respType, r, debug.Stack())
					resp = refuse("", "the daemon failed while working on sync; see quild.log")
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), syncDeadline)
			defer cancel()
			go func() {
				select {
				case <-d.shutdown:
					cancel()
				case <-ctx.Done():
				}
			}()
			resp = work(ctx)
		}()
		respondTo(conn, id, respType, resp)
	}()
}

// logSyncFailure gives quild.log the cause of a failure. It takes no part of
// the request: that holds the keys. text is the answer's Error, which holds none.
func logSyncFailure(what, step, code, text string) {
	if text != "" {
		log.Printf("sync: %s failed: step %q, code %q: %q", what, step, code, text)
	}
}

// The decode errors below are not repeated to the client: they can quote the
// payload, which holds keys.
const malformedSync = "malformed payload"

func (d *Daemon) handleSyncTestReq(conn *ipc.Conn, msg *ipc.Message) {
	refuse := func(code, text string) ipc.SyncTestRespPayload {
		return ipc.SyncTestRespPayload{Code: code, Error: text}
	}
	var req ipc.SyncTestReqPayload
	if msg.DecodePayload(&req) != nil {
		respondTo(conn, msg.ID, ipc.MsgSyncTestResp, refuse("", malformedSync))
		return
	}
	runSync(d, conn, msg.ID, ipc.MsgSyncTestResp, refuse, func(ctx context.Context) ipc.SyncTestRespPayload {
		resp := testSync(ctx, req)
		logSyncFailure("storage test", resp.FailedStep, resp.Code, resp.Error)
		return resp
	})
}

func (d *Daemon) handleSyncSetupReq(conn *ipc.Conn, msg *ipc.Message) {
	// keepKey is true from the moment a write of the key object may have
	// happened, so that every later failure says so, a panic too.
	var keepKey bool
	refuse := func(code, text string) ipc.SyncSetupRespPayload {
		resp := ipc.SyncSetupRespPayload{Code: code, Error: text, KeepKey: keepKey}
		if keepKey {
			resp.Error += "; " + syncKeepKey
		}
		return resp
	}
	var req ipc.SyncSetupReqPayload
	if msg.DecodePayload(&req) != nil {
		respondTo(conn, msg.ID, ipc.MsgSyncSetupResp, refuse("", malformedSync))
		return
	}
	runSync(d, conn, msg.ID, ipc.MsgSyncSetupResp, refuse, func(ctx context.Context) ipc.SyncSetupRespPayload {
		resp := setUpSync(ctx, req, &keepKey, refuse)
		logSyncFailure("set-up", resp.FailedStep, resp.Code, resp.Error)
		return resp
	})
}

// handleSyncOffReq stops sync and keeps everything: the secrets, the storage's
// address and what is in the storage.
func (d *Daemon) handleSyncOffReq(conn *ipc.Conn, msg *ipc.Message) {
	refuse := func(code, text string) ipc.SyncOffRespPayload {
		return ipc.SyncOffRespPayload{Code: code, Error: text}
	}
	runSync(d, conn, msg.ID, ipc.MsgSyncOffResp, refuse, func(context.Context) ipc.SyncOffRespPayload {
		err := mutateConfigFn(config.ConfigPath(), func(c *config.Config) { c.Sync.Enabled = false })
		if err != nil {
			return refuse("", "turn sync off: "+err.Error())
		}
		return ipc.SyncOffRespPayload{}
	})
}

// handleSyncStatusReq reads two small files and nothing from the network, so it
// answers on the dispatch goroutine.
func (d *Daemon) handleSyncStatusReq(conn *ipc.Conn, msg *ipc.Message) {
	respondTo(conn, msg.ID, ipc.MsgSyncStatusResp, syncStatus())
}

func syncStatus() ipc.SyncStatusRespPayload {
	cfg, err := config.Load(config.ConfigPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("sync status: %v", err)
		return ipc.SyncStatusRespPayload{Error: "config.toml does not read; see quild.log"}
	}
	resp := ipc.SyncStatusRespPayload{
		Enabled: cfg.Sync.Enabled, Endpoint: cfg.Sync.Endpoint, Region: cfg.Sync.Region, Bucket: cfg.Sync.Bucket, Prefix: cfg.Sync.Prefix,
	}
	_, err = loadSyncSecrets(cfg.Sync)
	switch {
	case err == nil:
		resp.SetUp = true
	// No keys is no error until [sync] says that sync is on.
	case !errors.Is(err, fs.ErrNotExist):
		resp.Error = err.Error()
	}
	return resp
}

var errSyncKeysUnusable = errors.New("the stored sync keys are missing or cannot be used; " + syncSetUpAgain)

// loadSyncSecrets is the one way to the stored keys: it gives them only for the
// storage that [sync] names, so that they are never sent to another. The error
// is fs.ErrNotExist when sync was never set up. Its text holds no path: a
// read-only client reads it.
func loadSyncSecrets(c config.SyncConfig) (syncsecret.Secrets, error) {
	s, err := syncsecret.Load(config.SyncDir())
	switch {
	case errors.Is(err, fs.ErrNotExist) && !c.Enabled:
		return syncsecret.Secrets{}, err
	case err != nil:
		log.Printf("sync: %v", err)
		return syncsecret.Secrets{}, errSyncKeysUnusable
	case s.Storage != (syncsecret.Storage{Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, Prefix: c.Prefix}):
		return syncsecret.Secrets{}, errors.New("the stored keys belong to another storage than [sync] in config.toml names; " + syncSetUpAgain)
	case s.AccessKey == "" || s.SecretKey == "":
		return syncsecret.Secrets{}, errSyncKeysUnusable
	}
	if _, err := syncformat.ParseKey(s.RecoveryKey); err != nil {
		return syncsecret.Secrets{}, errSyncKeysUnusable
	}
	return s, nil
}

// syncTarget is a request's storage after its checks.
type syncTarget struct {
	storage syncsecret.Storage
	config  objstore.Config
	warning string
}

// checkSyncStorage trims what was pasted and checks it. No error repeats a
// value that was sent.
func checkSyncStorage(s ipc.SyncStorage) (syncTarget, error) {
	for _, v := range []*string{&s.Endpoint, &s.Region, &s.Bucket, &s.Prefix, &s.AccessKey, &s.SecretKey} {
		*v = strings.TrimSpace(*v)
		if strings.ContainsFunc(*v, unicode.IsControl) {
			return syncTarget{}, errors.New("a value holds a line break or another control character")
		}
	}
	s.Endpoint = strings.TrimSuffix(s.Endpoint, "/")
	s.Prefix = strings.Trim(s.Prefix, "/")
	if s.Prefix == "" {
		s.Prefix = config.DefaultSyncPrefix
	}
	warning, err := objstore.CheckEndpoint(s.Endpoint)
	if err != nil {
		return syncTarget{}, err
	}
	switch {
	case strings.ContainsFunc(s.Region, unicode.IsSpace):
		return syncTarget{}, errors.New("the region must not hold a space")
	case s.Bucket == "":
		return syncTarget{}, errors.New("the bucket is needed")
	case s.AccessKey == "" || s.SecretKey == "":
		return syncTarget{}, errors.New("the access key and the secret key are both needed")
	case len(s.Prefix) > maxSyncPrefix || !fs.ValidPath(s.Prefix) || s.Prefix == "." || strings.Contains(s.Prefix, `\`):
		return syncTarget{}, fmt.Errorf("the prefix must be a path of at most %d bytes, with no empty, . or .. part and no backslash", maxSyncPrefix)
	}
	return syncTarget{
		storage: syncsecret.Storage{Endpoint: s.Endpoint, Region: s.Region, Bucket: s.Bucket, Prefix: s.Prefix},
		config: objstore.Config{
			Endpoint: s.Endpoint, Region: s.Region, Bucket: s.Bucket, Prefix: s.Prefix + "/",
			AccessKey: s.AccessKey, SecretKey: s.SecretKey,
		},
		warning: warning,
	}, nil
}

// probeStorage opens the storage and tests it. step is the failed step of the
// test, "" when the failure came before it.
func probeStorage(ctx context.Context, c objstore.Config) (store objstore.Store, step string, err error) {
	// Probe gets the store itself: a wrapper would hide what lets its writers
	// run at the same time.
	store, err = openStoreFn(c)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, syncProbeDeadline)
	defer cancel()
	if err := objstore.Probe(ctx, store); err != nil {
		var failed *objstore.ProbeError
		if errors.As(err, &failed) {
			step = failed.Step
		}
		return nil, step, err
	}
	return store, "", nil
}

// syncCode is the response Code for a storage's error. Unsuitable comes first:
// such an error can also be one of the others.
func syncCode(err error) string {
	for _, c := range []struct {
		err  error
		code string
	}{
		{objstore.ErrUnsuitable, ipc.SyncCodeUnsuitable},
		{objstore.ErrDenied, ipc.SyncCodeDenied},
		{objstore.ErrClock, ipc.SyncCodeClock},
		{objstore.ErrNoBucket, ipc.SyncCodeNoBucket},
		{objstore.ErrRegion, ipc.SyncCodeRegion},
		{objstore.ErrNotS3, ipc.SyncCodeNotS3},
		{objstore.ErrUnsupported, ipc.SyncCodeUnsupported},
		{objstore.ErrUnavailable, ipc.SyncCodeUnavailable},
		{context.DeadlineExceeded, ipc.SyncCodeUnavailable},
		{context.Canceled, ipc.SyncCodeUnavailable},
		{syncformat.ErrWrongKey, ipc.SyncCodeWrongKey},
		{errSyncKeyMissing, ipc.SyncCodeKeyMissing},
	} {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return ""
}

var (
	errSyncKeyMissing = errors.New("this storage has saved sessions but no recovery key object; choose another prefix")
	// errSyncHeadFound ends a listing at its first name.
	errSyncHeadFound = errors.New("a saved session was found")
)

// checkSyncKeyNotLost runs before anything says that the storage has no key, or
// makes one: a new key does not open the sessions that are there. The sessions
// are looked for before the key: another PC's set-up, running now, writes its
// key before any session, so sessions seen here and then no key means a loss.
func checkSyncKeyNotLost(ctx context.Context, store objstore.Store) error {
	err := store.List(ctx, syncHeads, func(objstore.Object) error { return errSyncHeadFound })
	if err == nil {
		return nil
	}
	if !errors.Is(err, errSyncHeadFound) {
		return fmt.Errorf("look for saved sessions on the storage: %w", err)
	}
	exists, err := hasSyncKey(ctx, store)
	if err == nil && !exists {
		return errSyncKeyMissing
	}
	return err
}

// hasSyncKey reports whether the storage has a recovery key. Only "not found" is
// a no: a wrong one would lead the user to make a second key.
func hasSyncKey(ctx context.Context, store objstore.Store) (bool, error) {
	_, _, err := store.Get(ctx, syncKeyObject, maxSyncKeyObject)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, objstore.ErrNotFound):
		return false, nil
	}
	return false, fmt.Errorf("look for a recovery key on the storage: %w", err)
}

func testSync(ctx context.Context, req ipc.SyncTestReqPayload) ipc.SyncTestRespPayload {
	target, err := checkSyncStorage(req.SyncStorage)
	if err != nil {
		return ipc.SyncTestRespPayload{Error: err.Error()}
	}
	resp := ipc.SyncTestRespPayload{Warning: target.warning}
	store, step, err := probeStorage(ctx, target.config)
	if err == nil {
		err = checkSyncKeyNotLost(ctx, store)
	}
	if err == nil {
		resp.KeyExists, err = hasSyncKey(ctx, store)
	}
	if err != nil {
		resp.FailedStep, resp.Code, resp.Error = step, syncCode(err), err.Error()
	}
	return resp
}

// openSyncKey reads the key object and opens it with key.
func openSyncKey(ctx context.Context, store objstore.Store, key syncformat.Key) error {
	sealed, _, err := store.Get(ctx, syncKeyObject, maxSyncKeyObject)
	if errors.Is(err, objstore.ErrNotFound) {
		return errors.New("this storage has no recovery key yet")
	}
	if err != nil {
		return fmt.Errorf("read the recovery key's object: %w", err)
	}
	if _, err := key.Open(sealed, maxSyncKeyObject); err != nil {
		return fmt.Errorf("open the recovery key's object: %w", err)
	}
	return nil
}

// createSyncKey makes key the storage's recovery key. It never replaces one.
// mayHold is true unless it is certain that the storage did not take the key.
func createSyncKey(ctx context.Context, store objstore.Store, key syncformat.Key) (code string, mayHold bool, err error) {
	sealed, err := key.Seal([]byte("quil sync v1 " + syncformat.PieceName()))
	if err != nil {
		return "", false, fmt.Errorf("seal the recovery key's object: %w", err)
	}
	_, _, err = store.Put(ctx, syncKeyObject, sealed, objstore.Cond{IfNoneMatch: true})
	mayHold = true
	switch {
	case err == nil:
		return "", true, nil
	case errors.Is(err, objstore.ErrDenied), errors.Is(err, objstore.ErrClock), errors.Is(err, objstore.ErrNoBucket):
		mayHold = false
	case errors.Is(err, objstore.ErrPrecondition), errors.Is(err, objstore.ErrUnavailable),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		// The write may have happened: its answer got lost, or a proxy sent it
		// twice and the second one was refused. Only the object tells whose key
		// it is; while it cannot be read, the key must be kept.
		switch readErr := openSyncKey(ctx, store, key); {
		case readErr == nil:
			return "", true, nil
		case errors.Is(readErr, syncformat.ErrWrongKey):
			return ipc.SyncCodeKeyExists, false, errors.New(syncKeyExistsAs)
		}
	}
	return syncCode(err), mayHold, fmt.Errorf("write the recovery key's object: %w", err)
}

func setUpSync(ctx context.Context, req ipc.SyncSetupReqPayload, keepKey *bool,
	refuse func(code, text string) ipc.SyncSetupRespPayload) ipc.SyncSetupRespPayload {
	fail := func(code string, err error) ipc.SyncSetupRespPayload { return refuse(code, err.Error()) }
	target, err := checkSyncStorage(req.SyncStorage)
	if err != nil {
		return fail("", err)
	}
	interval := strings.TrimSpace(req.SessionInterval)
	if interval != "" {
		row, ok := config.LookupSetting("sync.session_interval")
		if !ok {
			return fail("", errors.New("no session interval setting"))
		}
		var checked config.Config
		if err := row.Set(&checked, interval); err != nil {
			return fail("", fmt.Errorf("session interval: %w", err))
		}
	}
	key, err := syncformat.ParseKey(req.RecoveryKey)
	if err != nil {
		return fail(ipc.SyncCodeWrongKey, err)
	}
	// What can fail on this computer is tried first: a failure after the key
	// object exists leaves a storage with a key and a PC without a set-up.
	if err := syncsecret.Check(config.SyncDir()); err != nil {
		return fail("", err)
	}
	if _, err := config.Load(config.ConfigPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("", fmt.Errorf("read config.toml: %w", err))
	}

	store, step, err := probeStorage(ctx, target.config)
	if err != nil {
		resp := fail(syncCode(err), err)
		resp.FailedStep = step
		return resp
	}
	// Again, because the storage can have changed since its test.
	if err := checkSyncKeyNotLost(ctx, store); err != nil {
		return fail(syncCode(err), err)
	}
	if req.CreateKey {
		*keepKey = true // unknown while the write runs
		code, mayHold, err := createSyncKey(ctx, store, key)
		*keepKey = mayHold
		if err != nil {
			return fail(code, err)
		}
	} else if err := openSyncKey(ctx, store, key); err != nil {
		return fail(syncCode(err), err)
	}

	secrets := syncsecret.Secrets{
		RecoveryKey: key.Reveal(), AccessKey: target.config.AccessKey, SecretKey: target.config.SecretKey,
		Storage: target.storage,
	}
	// Stopped or out of time: the client gets no answer it can act on.
	if err := ctx.Err(); err != nil {
		return fail(syncCode(err), fmt.Errorf("the set-up was not saved: %w", err))
	}
	if err := saveSync(secrets, interval); err != nil {
		return fail("", err)
	}
	return ipc.SyncSetupRespPayload{}
}

// saveSync stores the keys, then [sync]. When either fails, the old keys are put
// back, after a panic too; config.toml is written in one step, so a failure
// leaves the old one.
func saveSync(s syncsecret.Secrets, interval string) (result error) {
	dir := config.SyncDir()
	restore, err := backupSecretsFn(dir)
	if err != nil {
		return err
	}
	saved := false
	defer func() {
		if saved {
			return
		}
		if restoreErr := restore(); restoreErr != nil {
			// Logged as well: after a panic the result goes nowhere.
			log.Printf("sync: put the old keys back: %v", restoreErr)
			result = fmt.Errorf("%w; the old sync keys could not be put back (%v), so %s", result, restoreErr, syncSetUpAgain)
		}
	}()
	err = saveSecretsFn(dir, s)
	if err == nil {
		// Load fails on a file that does not parse, so it is never replaced.
		err = mutateConfigFn(config.ConfigPath(), func(c *config.Config) {
			c.Sync.Enabled = true
			c.Sync.Endpoint, c.Sync.Region = s.Storage.Endpoint, s.Storage.Region
			c.Sync.Bucket, c.Sync.Prefix = s.Storage.Bucket, s.Storage.Prefix
			if interval != "" {
				c.Sync.SessionInterval = interval
			}
		})
		if err != nil {
			err = fmt.Errorf("save config.toml: %w", err)
		}
	}
	saved = err == nil
	return err
}
