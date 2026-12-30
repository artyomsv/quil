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
	"github.com/artyomsv/quil/internal/s3addr"
	"github.com/artyomsv/quil/internal/syncformat"
	"github.com/artyomsv/quil/internal/syncsecret"
)

// Seams for tests: the storage, and each step of the save and of the status.
var (
	openStoreFn     = objstore.OpenS3
	backupSecretsFn = syncsecret.Backup
	saveSecretsFn   = syncsecret.Save
	mutateConfigFn  = config.MutateDurable
	loadConfigFn    = config.Load
)

// How long a client waits for an answer when the disk or the storage is stuck.
// Variables for the tests.
var (
	syncStatusWait = 5 * time.Second
	// syncAnswerWait is between syncDeadline, which ends every request to the
	// storage, and the 60 s of the command.
	syncAnswerWait = syncDeadline + 5*time.Second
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

	// maxSyncStatusReads is how many of the daemon's blocked file calls (browse.go)
	// may be there before a status is refused; the rest stay for the dialogs.
	maxSyncStatusReads = 4

	// Both count from the start of Stop. `quil daemon restart` kills a daemon that
	// has not ended after 5 s, and the rest of Stop needs its part of those.
	//
	// syncStopWait is for a running set-up or test. Its requests to the storage are
	// cancelled at once, so what remains is the removal of the test objects, for
	// which Probe may take 15 s. A storage that answers needs less than a second,
	// and a few small test objects left behind harm nobody.
	//
	// syncStopSaveWait is for a save on this disk that has started. It takes
	// milliseconds unless the disk is stuck, and then nothing here can help: the
	// process ends in the middle of it, and the next start finds the old set-up or
	// the new one (see saveSync).
	syncStopWait     = 2 * time.Second
	syncStopSaveWait = 3 * time.Second

	syncSetUpAgain   = "run `quil sync setup` again"
	syncNotConfirmed = "the disk did not confirm that config.toml is saved, so a power cut could bring the setting from before back; " +
		"after one, look at `quil sync status`"
	syncKeyExistsAs = "this storage already has a recovery key; enter that key"
	syncKeepKey     = "the storage may now use this recovery key; keep it and run quil sync setup again"
)

// syncWork is a set-up, a test or an off.
type syncWork[T any] struct {
	respType string
	refuse   func(code, text string) T
	run      func(context.Context) T
	// noResult is the answer when run does not end in time. run may still end
	// well, so it claims nothing.
	noResult T
	// endsWithConn: nobody needs the result once the client is gone. A set-up goes
	// on then, because a half of one is worth less than all of it.
	endsWithConn bool
}

// runSync runs w on its own goroutine, because it waits for a network and a
// disk. One at a time for the whole daemon: two set-ups at once could save the
// keys of one beside the address of the other. After Stop has begun to wait
// there is no slot any more.
func runSync[T any](d *Daemon, conn *ipc.Conn, id string, w syncWork[T]) {
	select {
	case d.syncSlot <- struct{}{}:
	default:
		respondTo(conn, id, w.respType, w.refuse(ipc.SyncCodeBusy,
			"another sync set-up, test or off is running; try again when it has finished"))
		return
	}
	result := make(chan T, 1)
	go func() {
		var resp T
		// Released before the answer, so that the next request can follow it.
		defer func() { result <- resp }()
		defer func() { <-d.syncSlot }()
		defer func() {
			if r := recover(); r != nil {
				// The type only: the value can quote what was sent.
				log.Printf("sync: %s: panic (%T)\n%s", w.respType, r, debug.Stack())
				resp = w.refuse("", "the daemon failed while working on sync; see quild.log")
			}
		}()
		base, stop := context.Background(), func() {}
		if w.endsWithConn {
			base, stop = connContext(conn)
		}
		defer stop()
		ctx, cancel := context.WithTimeout(base, syncDeadline)
		defer cancel()
		go func() {
			select {
			case <-d.shutdown:
				cancel()
			case <-ctx.Done():
			}
		}()
		resp = w.run(ctx)
	}()
	go answerSync(conn, id, w.respType, result, syncAnswerWait, w.noResult)
}

// answerSync sends the result, or late when there is none after wait. When the
// conn closes it waits no longer: a stuck disk must hold neither the client nor
// anything of a client that is gone.
func answerSync[T any](conn *ipc.Conn, id, respType string, result <-chan T, wait time.Duration, late T) {
	var gone <-chan struct{}
	if conn != nil {
		gone = conn.Done()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case resp := <-result:
		respondTo(conn, id, respType, resp)
	case <-timer.C:
		log.Printf("sync: %s: no result after %v", respType, wait)
		respondTo(conn, id, respType, late)
	case <-gone:
	}
}

var errSyncStopping = errors.New("the daemon is stopping, so nothing was saved")

// localSyncSave runs save, which only writes to this computer's disk, so that
// Stop can wait for it. Once the daemon stops, none is started.
func (d *Daemon) localSyncSave(save func() error) error {
	select {
	case d.syncSave <- struct{}{}:
	case <-d.shutdown: // stopSync may keep it for good
		return errSyncStopping
	}
	defer func() { <-d.syncSave }()
	if d.shuttingDown() {
		return errSyncStopping
	}
	return save()
}

// stopSync waits until a set-up, test or off has ended, but not longer than
// syncStopWait after begun, and for a save on this disk that has started not
// longer than syncStopSaveWait. d.shutdown is closed already, which cancels the
// work and keeps another save from starting.
func (d *Daemon) stopSync(begun time.Time) {
	// Kept once taken: nothing may start any more.
	if takeUntil(d.syncSlot, begun.Add(syncStopWait)) {
		return
	}
	log.Print("stop: a sync set-up or test was still running; objects of the storage test may be left under v1/probe/")
	if !takeUntil(d.syncSave, begun.Add(syncStopSaveWait)) {
		log.Print("stop: the disk did not finish a save of the sync set-up; the next start uses the old set-up or the new one")
	}
}

// takeUntil takes the slot, also after until when it is free.
func takeUntil(slot chan<- struct{}, until time.Time) bool {
	select {
	case slot <- struct{}{}:
		return true
	default:
	}
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case slot <- struct{}{}:
		return true
	case <-timer.C:
		return false
	}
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
	runSync(d, conn, msg.ID, syncWork[ipc.SyncTestRespPayload]{
		respType: ipc.MsgSyncTestResp, refuse: refuse, endsWithConn: true,
		noResult: refuse(ipc.SyncCodeNoResult, "the storage test did not end in time"),
		run: func(ctx context.Context) ipc.SyncTestRespPayload {
			resp := testSync(ctx, req)
			logSyncFailure("storage test", resp.FailedStep, resp.Code, resp.Error)
			return resp
		},
	})
}

// syncSetupNotes is what a set-up has to tell whatever comes after it, a panic
// too.
type syncSetupNotes struct {
	// keepKey is true from the moment a write of the key object may have
	// happened.
	keepKey bool
	warning string
}

func (d *Daemon) handleSyncSetupReq(conn *ipc.Conn, msg *ipc.Message) {
	var notes syncSetupNotes
	refuse := func(code, text string) ipc.SyncSetupRespPayload {
		resp := ipc.SyncSetupRespPayload{Code: code, Error: text, KeepKey: notes.keepKey, Warning: notes.warning}
		if notes.keepKey {
			resp.Error += "; " + syncKeepKey
		}
		return resp
	}
	var req ipc.SyncSetupReqPayload
	if msg.DecodePayload(&req) != nil {
		respondTo(conn, msg.ID, ipc.MsgSyncSetupResp, refuse("", malformedSync))
		return
	}
	runSync(d, conn, msg.ID, syncWork[ipc.SyncSetupRespPayload]{
		respType: ipc.MsgSyncSetupResp, refuse: refuse,
		// Not through refuse: notes belongs to the work, which still runs.
		noResult: ipc.SyncSetupRespPayload{Code: ipc.SyncCodeNoResult, KeepKey: req.CreateKey,
			Error: "the set-up did not end in time; this computer's disk may be stuck"},
		run: func(ctx context.Context) ipc.SyncSetupRespPayload {
			resp := d.setUpSync(ctx, req, &notes, refuse)
			logSyncFailure("set-up", resp.FailedStep, resp.Code, resp.Error)
			return resp
		},
	})
}

// handleSyncOffReq stops sync and keeps everything: the secrets, the storage's
// address and what is in the storage.
func (d *Daemon) handleSyncOffReq(conn *ipc.Conn, msg *ipc.Message) {
	refuse := func(code, text string) ipc.SyncOffRespPayload {
		return ipc.SyncOffRespPayload{Code: code, Error: text}
	}
	runSync(d, conn, msg.ID, syncWork[ipc.SyncOffRespPayload]{
		respType: ipc.MsgSyncOffResp, refuse: refuse,
		noResult: refuse(ipc.SyncCodeNoResult,
			"this computer's disk did not answer in time"),
		run: func(context.Context) ipc.SyncOffRespPayload {
			err := d.localSyncSave(func() error {
				return mutateConfigFn(config.ConfigPath(), func(c *config.Config) { c.Sync.Enabled = false })
			})
			if errors.Is(err, config.ErrNotConfirmed) {
				log.Printf("sync: off: %v", err)
				return ipc.SyncOffRespPayload{Warning: syncNotConfirmed}
			}
			if err != nil {
				return refuse("", "turn sync off: "+err.Error())
			}
			return ipc.SyncOffRespPayload{}
		},
	})
}

const syncDiskStuck = "the daemon is waiting for its disk; try again"

// handleSyncStatusReq reads two small files and nothing from the network. It
// does so on its own goroutine, because a disk can hang too and the conn's other
// requests must not wait for it. A read that hangs keeps its place among the
// daemon's blocked file calls, but not the client. Every status reads the files
// itself: one that is asked for after the answer to a set-up or an off shows
// what that did.
func (d *Daemon) handleSyncStatusReq(conn *ipc.Conn, msg *ipc.Message) {
	stuck := ipc.SyncStatusRespPayload{Error: syncDiskStuck}
	if !claimBlockingFSCallUpTo(maxSyncStatusReads) {
		respondTo(conn, msg.ID, ipc.MsgSyncStatusResp, stuck)
		return
	}
	result := make(chan ipc.SyncStatusRespPayload, 1)
	go func() {
		resp := func() ipc.SyncStatusRespPayload {
			defer releaseBlockingFSCall()
			return syncStatus()
		}()
		result <- resp
	}()
	go answerSync(conn, msg.ID, ipc.MsgSyncStatusResp, result, syncStatusWait, stuck)
}

func syncStatus() ipc.SyncStatusRespPayload {
	resp, err := readSyncStatus()
	if errors.Is(err, errSyncOtherStorage) {
		// A set-up that ended between the two reads looks like this once.
		resp, _ = readSyncStatus()
	}
	return resp
}

// readSyncStatus also returns the error that resp.Error is made of.
func readSyncStatus() (resp ipc.SyncStatusRespPayload, err error) {
	cfg, err := loadConfigFn(config.ConfigPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("sync status: %v", err)
		return ipc.SyncStatusRespPayload{Error: "config.toml does not read; see quild.log"}, err
	}
	resp.Enabled = cfg.Sync.Enabled
	if neverSetUp(cfg.Sync) {
		return resp, nil
	}
	// The file can be edited by hand, and an address can hold a password. Only
	// what a set-up would accept goes to the client, which can be a read-only one.
	storage := syncStorageOf(cfg.Sync)
	if checked, err := checkSyncLocation(storage); err != nil || checked != storage {
		resp.Error = errSyncLocation.Error()
		return resp, errSyncLocation
	}
	resp.Endpoint, resp.Region, resp.Bucket, resp.Prefix = storage.Endpoint, storage.Region, storage.Bucket, storage.Prefix
	_, err = loadSyncSecrets(cfg.Sync)
	switch {
	case err == nil:
		resp.SetUp = true
	// No keys is no error until [sync] says that sync is on.
	case !errors.Is(err, fs.ErrNotExist):
		resp.Error = err.Error()
	}
	return resp, err
}

var (
	errSyncKeysUnusable = errors.New("the stored sync keys are missing or cannot be used; " + syncSetUpAgain)
	errSyncOtherStorage = errors.New("the stored keys belong to another storage than [sync] in config.toml names; " + syncSetUpAgain)
	errSyncLocation     = errors.New("[sync] in config.toml names no valid storage; " + syncSetUpAgain)
)

func syncStorageOf(c config.SyncConfig) syncsecret.Storage {
	return syncsecret.Storage{Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, Prefix: c.Prefix}
}

// neverSetUp: [sync] names no storage. Secrets can be there all the same, from
// a first set-up that ended before it saved the config.
func neverSetUp(c config.SyncConfig) bool {
	return !c.Enabled && c.Endpoint == "" && c.Bucket == ""
}

// loadSyncSecrets is the one way to the stored keys: it gives them only for the
// storage that [sync] names, so that they are never sent to another. The error
// is fs.ErrNotExist when sync was never set up. Its text holds no path: a
// read-only client reads it.
func loadSyncSecrets(c config.SyncConfig) (syncsecret.Secrets, error) {
	if neverSetUp(c) {
		return syncsecret.Secrets{}, fs.ErrNotExist
	}
	s, err := syncsecret.Load(config.SyncDir(), syncStorageOf(c))
	switch {
	case errors.Is(err, fs.ErrNotExist) && !c.Enabled:
		return syncsecret.Secrets{}, err
	case errors.Is(err, syncsecret.ErrOtherStorage):
		return syncsecret.Secrets{}, errSyncOtherStorage
	case err != nil:
		log.Printf("sync: %v", err)
		return syncsecret.Secrets{}, errSyncKeysUnusable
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
}

var errSyncControl = errors.New("a value holds a line break or another control character")

// checkSyncStorage trims what was pasted and checks it. No error repeats a
// value that was sent.
func checkSyncStorage(s ipc.SyncStorage) (syncTarget, error) {
	access, secret := strings.TrimSpace(s.AccessKey), strings.TrimSpace(s.SecretKey)
	if strings.ContainsFunc(access+secret, unicode.IsControl) {
		return syncTarget{}, errSyncControl
	}
	storage, err := checkSyncLocation(syncsecret.Storage{Endpoint: s.Endpoint, Region: s.Region, Bucket: s.Bucket, Prefix: s.Prefix})
	if err != nil {
		return syncTarget{}, err
	}
	if access == "" || secret == "" {
		return syncTarget{}, errors.New("the access key and the secret key are both needed")
	}
	return syncTarget{
		storage: storage,
		config: objstore.Config{
			Endpoint: storage.Endpoint, Region: storage.Region, Bucket: storage.Bucket, Prefix: storage.Prefix + "/",
			AccessKey: access, SecretKey: secret,
		},
	}, nil
}

// checkSyncLocation returns s as it is stored: without the spaces of a paste,
// and with the default prefix when it names none. The warning about http is the
// client's to show, because it has to come before anything is sent.
func checkSyncLocation(s syncsecret.Storage) (syncsecret.Storage, error) {
	for _, v := range []*string{&s.Region, &s.Bucket, &s.Prefix} {
		*v = strings.TrimSpace(*v)
	}
	s.Endpoint = s3addr.Clean(s.Endpoint)
	if strings.ContainsFunc(s.Endpoint+s.Region+s.Bucket+s.Prefix, unicode.IsControl) {
		return syncsecret.Storage{}, errSyncControl
	}
	s.Prefix = strings.Trim(s.Prefix, "/")
	if s.Prefix == "" {
		s.Prefix = config.DefaultSyncPrefix
	}
	if _, err := s3addr.Check(s.Endpoint); err != nil {
		return syncsecret.Storage{}, err
	}
	switch {
	case strings.ContainsFunc(s.Region, unicode.IsSpace):
		return syncsecret.Storage{}, errors.New("the region must not hold a space")
	case s.Bucket == "":
		return syncsecret.Storage{}, errors.New("the bucket is needed")
	case objstore.CheckBucket(s.Bucket) != nil:
		// The library's own text can quote the name.
		return syncsecret.Storage{}, errors.New("the bucket's name is not valid: it has 3 to 63 letters, digits, dots and hyphens")
	case len(s.Prefix) > maxSyncPrefix || !fs.ValidPath(s.Prefix) || s.Prefix == "." || strings.Contains(s.Prefix, `\`):
		return syncsecret.Storage{}, fmt.Errorf("the prefix must be a path of at most %d bytes, with no empty, . or .. part and no backslash", maxSyncPrefix)
	}
	return s, nil
}

// probeStorage opens the storage and tests it. step is the failed step of the
// test, "" when the failure came before it. warning names what the test could
// not remove again; it does not depend on the result.
func probeStorage(ctx context.Context, c objstore.Config) (store objstore.Store, warning, step string, err error) {
	// Probe gets the store itself: a wrapper would hide what lets its writers
	// run at the same time.
	store, err = openStoreFn(c)
	if err != nil {
		return nil, "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, syncProbeDeadline)
	defer cancel()
	left, err := objstore.Probe(ctx, store)
	if left.Err != nil {
		warning = fmt.Sprintf("the test may have left objects of its own in the bucket (%v); you can delete the folder %s%s there",
			left.Err, c.Prefix, left.Dir)
		log.Printf("sync: %s", warning)
	}
	if err != nil {
		var failed *objstore.ProbeError
		if errors.As(err, &failed) {
			step = failed.Step
		}
		return nil, warning, step, err
	}
	return store, warning, "", nil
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
		{errSyncStopping, ipc.SyncCodeUnavailable},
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
	err := store.List(ctx, syncHeads, func(o objstore.Object) error {
		if o.Name == syncHeads {
			return nil // an empty object that some tools create to show a folder
		}
		return errSyncHeadFound
	})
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
	store, warning, step, err := probeStorage(ctx, target.config)
	resp := ipc.SyncTestRespPayload{Warning: warning}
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

func (d *Daemon) setUpSync(ctx context.Context, req ipc.SyncSetupReqPayload, notes *syncSetupNotes,
	refuse func(code, text string) ipc.SyncSetupRespPayload) ipc.SyncSetupRespPayload {
	fail := func(code string, err error) ipc.SyncSetupRespPayload { return refuse(code, err.Error()) }
	target, err := checkSyncStorage(req.SyncStorage)
	if err != nil {
		return fail("", err)
	}
	interval := strings.TrimSpace(req.SessionInterval)
	if interval != "" {
		if err := new(config.SyncConfig).SetInterval(interval); err != nil {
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

	store, warning, step, err := probeStorage(ctx, target.config)
	notes.warning = warning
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
		notes.keepKey = true // unknown while the write runs
		code, mayHold, err := createSyncKey(ctx, store, key)
		notes.keepKey = mayHold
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
	err = d.localSyncSave(func() error { return saveSync(secrets, interval) })
	switch {
	case errors.Is(err, config.ErrNotConfirmed):
		// Both files are written and fit, so sync is set up.
		log.Printf("sync: set-up: %v", err)
		if notes.warning != "" {
			notes.warning += ". Also: "
		}
		notes.warning += syncNotConfirmed
	case err != nil:
		return fail(syncCode(err), err)
	}
	return ipc.SyncSetupRespPayload{Warning: notes.warning}
}

// saveSync stores the keys, then [sync]. When either fails, the secrets file is
// made what it was, after a panic too; config.toml is written in one step, so a
// failure leaves the old one. config.ErrNotConfirmed is no such failure: both
// files are written.
//
// The process can also be killed between any two of these steps, with nobody to
// undo them. So the file holds the old storage's keys beside the new ones until
// [sync] names the new storage: whatever the config says then, its keys are
// there. For new keys of the same storage that is not needed: they were tested
// and fit both configs.
func saveSync(s syncsecret.Secrets, interval string) (result error) {
	dir, path := config.SyncDir(), config.ConfigPath()
	cfg, err := loadConfigFn(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read config.toml: %w", err)
	}
	var previous *syncsecret.Secrets
	if old, err := loadSyncSecrets(cfg.Sync); err == nil && old.Storage != s.Storage {
		previous = &old
	}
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
			log.Printf("sync: undo the save of the keys: %v", restoreErr)
			result = fmt.Errorf("%w; the file with the sync keys could not be made what it was (%v); see `quil sync status`", result, restoreErr)
		}
	}()
	err = saveSecretsFn(dir, s, previous)
	if err == nil {
		// It fails on a file that does not parse, so that one is never replaced.
		err = mutateConfigFn(path, func(c *config.Config) {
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
	// Not confirmed is written all the same. The old storage's keys then stay
	// beside the new ones, for the old config that a power cut can bring back.
	saved = err == nil || errors.Is(err, config.ErrNotConfirmed)
	if err == nil && previous != nil {
		forgetPreviousSecrets(dir, s)
	}
	return err
}

// forgetPreviousSecrets removes the old storage's keys. The disk has confirmed
// the config that no longer names it. A failure is only logged: the set-up
// works, and the next one removes them.
func forgetPreviousSecrets(dir string, s syncsecret.Secrets) {
	err := saveSecretsFn(dir, s, nil)
	if err != nil {
		log.Printf("sync: the keys of the previous storage stay in the secrets file: %v", err)
	}
}
