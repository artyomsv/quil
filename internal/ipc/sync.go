package ipc

// Session sync set-up. The requests carry the storage's keys and the recovery
// key, so only the status is open to a network client (clientauth's table).
const (
	MsgSyncTestReq    = "sync_test_req"
	MsgSyncTestResp   = "sync_test_resp"
	MsgSyncSetupReq   = "sync_setup_req"
	MsgSyncSetupResp  = "sync_setup_resp"
	MsgSyncOffReq     = "sync_off_req"
	MsgSyncOffResp    = "sync_off_resp"
	MsgSyncStatusReq  = "sync_status_req"
	MsgSyncStatusResp = "sync_status_resp"
)

// The values of a response's Code, so that a client acts without reading the
// English Error. "" is every failure that has no action of its own.
const (
	SyncCodeDenied      = "denied"
	SyncCodeClock       = "clock"
	SyncCodeNoBucket    = "no_bucket"
	SyncCodeRegion      = "region"
	SyncCodeNotS3       = "not_s3"
	SyncCodeUnsuitable  = "unsuitable"
	SyncCodeUnsupported = "unsupported"
	SyncCodeUnavailable = "unavailable"
	SyncCodeWrongKey    = "wrong_key"
	SyncCodeKeyExists   = "key_exists"
	// SyncCodeKeyMissing: the storage has saved sessions and no recovery key
	// object. A new key could not open them.
	SyncCodeKeyMissing = "key_missing"
	SyncCodeBusy       = "busy"
	// SyncCodeNoResult: the work did not end in time and may still end well.
	SyncCodeNoResult = "no_result"
	// SyncCodeNotDurable: the work is done and in config.toml, but the disk did not
	// confirm it, so a power cut can undo it.
	SyncCodeNotDurable = "not_durable"
)

// SyncStorage is what reaches a storage.
type SyncStorage struct {
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix,omitempty"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

// SyncTestReqPayload asks the daemon to test a storage. Nothing is stored.
type SyncTestReqPayload struct {
	SyncStorage
}

type SyncTestRespPayload struct {
	// KeyExists means something only when Error is empty.
	KeyExists bool `json:"key_exists"`
	// Warning is for the user to read. It does not depend on Error.
	Warning    string `json:"warning,omitempty"`
	FailedStep string `json:"failed_step,omitempty"`
	Code       string `json:"code,omitempty"`
	Error      string `json:"error,omitempty"`
}

// SyncSetupReqPayload asks the daemon to store a set-up. CreateKey means the
// storage has no recovery key yet and RecoveryKey is to become it.
type SyncSetupReqPayload struct {
	SyncStorage
	RecoveryKey string `json:"recovery_key"`
	CreateKey   bool   `json:"create_key,omitempty"`
	// SessionInterval keeps the stored value when empty.
	SessionInterval string `json:"session_interval,omitempty"`
}

type SyncSetupRespPayload struct {
	FailedStep string `json:"failed_step,omitempty"`
	Code       string `json:"code,omitempty"`
	// KeepKey: the storage may hold the recovery key that was sent although this is
	// no success, so the user must not throw it away.
	KeepKey bool `json:"keep_key,omitempty"`
	// Warning is for the user to read. It does not depend on Error.
	Warning string `json:"warning,omitempty"`
	Error   string `json:"error,omitempty"`
}

type SyncOffRespPayload struct {
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// SyncStatusRespPayload holds no secret: a read-only browser may ask for it.
type SyncStatusRespPayload struct {
	Enabled  bool   `json:"enabled"`
	SetUp    bool   `json:"set_up"`
	Endpoint string `json:"endpoint,omitempty"`
	Region   string `json:"region,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
	Error    string `json:"error,omitempty"`
}
