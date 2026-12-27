package ipc

// Session archive (docs/roadmap/session-sync.md, phase 1): close an agent pane
// but keep its session, list what is kept, open it again, or delete it. Every
// request is id-bearing and answered with its own response.
const (
	MsgArchivePaneReq     = "archive_pane_req"     // client → daemon (ArchivePaneReqPayload)
	MsgArchivePaneResp    = "archive_pane_resp"    // daemon → client (ArchivePaneRespPayload)
	MsgArchiveListReq     = "archive_list_req"     // client → daemon (ArchiveListReqPayload)
	MsgArchiveListResp    = "archive_list_resp"    // daemon → client (ArchiveListRespPayload)
	MsgArchiveRestoreReq  = "archive_restore_req"  // client → daemon (ArchiveRestoreReqPayload)
	MsgArchiveRestoreResp = "archive_restore_resp" // daemon → client (ArchiveRestoreRespPayload)
	MsgArchiveDeleteReq   = "archive_delete_req"   // client → daemon (ArchiveDeleteReqPayload)
	MsgArchiveDeleteResp  = "archive_delete_resp"  // daemon → client (ArchiveDeleteRespPayload)
)

// MaxArchiveList is the size of one page of the listing, newest first.
const MaxArchiveList = 500

// ArchivePaneReqPayload archives one pane. StopUnknown is the user's answer to
// WorkUnknown: stop the agent although nobody knows whether it is working.
type ArchivePaneReqPayload struct {
	PaneID      string `json:"pane_id"`
	StopUnknown bool   `json:"stop_unknown,omitempty"`
}

// ArchivePaneRespPayload: an empty Error means the pane is archived and gone.
// Notice is set when it is, but something was left behind. WorkUnknown comes
// with an Error: nothing was done, and the user has to decide (StopUnknown).
type ArchivePaneRespPayload struct {
	PaneID      string `json:"pane_id"`
	Error       string `json:"error,omitempty"`
	Notice      string `json:"notice,omitempty"`
	WorkUnknown bool   `json:"work_unknown,omitempty"`
}

// ArchivedSession is one row of the listing. Rev goes back in a restore or a
// delete: the id is the pane's, so it can name a newer entry by then.
type ArchivedSession struct {
	ID         string `json:"id"`
	Rev        string `json:"rev"`
	Agent      string `json:"agent"`
	Title      string `json:"title,omitempty"`
	LastPrompt string `json:"last_prompt,omitempty"`
	Name       string `json:"name,omitempty"`
	CWD        string `json:"cwd"`
	Branch     string `json:"branch,omitempty"`
	ArchivedMs int64  `json:"archived_ms"`
	SizeBytes  int64  `json:"size_bytes"`
}

// ArchiveListReqPayload asks for the page that starts at Offset.
type ArchiveListReqPayload struct {
	Offset int `json:"offset,omitempty"`
}

// ArchiveListRespPayload carries one page of the kept sessions, newest first.
// Truncated says that more follow after this page. Unreadable counts entries this daemon cannot read (damaged, or a newer format).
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
	Rev       string `json:"rev"`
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
	ID  string `json:"id"`
	Rev string `json:"rev"`
}

type ArchiveDeleteRespPayload struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}
