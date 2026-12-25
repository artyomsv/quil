package ipc

// Session archive (docs/roadmap/session-sync.md, phase 1): close an agent pane
// but keep its session, list what is kept, open it again, or delete it. Every
// request is id-bearing and answered with its own response.
const (
	MsgArchivePaneReq     = "archive_pane_req"     // client → daemon (ArchivePaneReqPayload)
	MsgArchivePaneResp    = "archive_pane_resp"    // daemon → client (ArchivePaneRespPayload)
	MsgArchiveListReq     = "archive_list_req"     // client → daemon (empty)
	MsgArchiveListResp    = "archive_list_resp"    // daemon → client (ArchiveListRespPayload)
	MsgArchiveRestoreReq  = "archive_restore_req"  // client → daemon (ArchiveRestoreReqPayload)
	MsgArchiveRestoreResp = "archive_restore_resp" // daemon → client (ArchiveRestoreRespPayload)
	MsgArchiveDeleteReq   = "archive_delete_req"   // client → daemon (ArchiveDeleteReqPayload)
	MsgArchiveDeleteResp  = "archive_delete_resp"  // daemon → client (ArchiveDeleteRespPayload)
)

// MaxArchiveList caps one listing, newest first.
const MaxArchiveList = 500

type ArchivePaneReqPayload struct {
	PaneID string `json:"pane_id"`
}

// ArchivePaneRespPayload: an empty Error means the pane is archived and gone.
// Notice is set when it is, but something was left behind.
type ArchivePaneRespPayload struct {
	PaneID string `json:"pane_id"`
	Error  string `json:"error,omitempty"`
	Notice string `json:"notice,omitempty"`
}

// ArchivedSession is one row of the listing.
type ArchivedSession struct {
	ID         string `json:"id"`
	Agent      string `json:"agent"`
	Title      string `json:"title,omitempty"`
	LastPrompt string `json:"last_prompt,omitempty"`
	Name       string `json:"name,omitempty"`
	CWD        string `json:"cwd"`
	Branch     string `json:"branch,omitempty"`
	ArchivedMs int64  `json:"archived_ms"`
	SizeBytes  int64  `json:"size_bytes"`
}

// ArchiveListRespPayload carries the kept sessions, newest first. Unreadable
// counts entries this daemon cannot read (damaged, or a newer format).
type ArchiveListRespPayload struct {
	Sessions   []ArchivedSession `json:"sessions,omitempty"`
	Truncated  bool              `json:"truncated,omitempty"`
	Unreadable int               `json:"unreadable,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// ArchiveRestoreReqPayload opens a kept session in a new tab of ProjectID
// (empty: the active project). CWD replaces the recorded folder when set.
type ArchiveRestoreReqPayload struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id,omitempty"`
	CWD       string `json:"cwd,omitempty"`
}

// ArchiveRestoreRespPayload: FolderMissing says the folder does not exist on
// the daemon's machine, so the client can ask for another one.
type ArchiveRestoreRespPayload struct {
	ID            string `json:"id"`
	TabID         string `json:"tab_id,omitempty"`
	Error         string `json:"error,omitempty"`
	FolderMissing bool   `json:"folder_missing,omitempty"`
}

type ArchiveDeleteReqPayload struct {
	ID string `json:"id"`
}

type ArchiveDeleteRespPayload struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}
