package syncformat

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/archive"
)

var (
	testHash  = strings.Repeat("0f", 32)
	testPiece = strings.Repeat("c1", 16)
)

// entryOf is the entry name of the session of validHead.
func entryOf(k Key) string { return k.EntryName("TEST-agent", "TEST-session") }

// ownPieces renames the pieces, so that a version shares none with another.
func ownPieces(v Version, first, second string) Version {
	v.Pieces[0].Name, v.Pieces[1].Name = strings.Repeat(first, 16), strings.Repeat(second, 16)
	return v
}

// validVersion has its ranges out of offset order, one empty file and one side
// file, so that each bad case can change one thing.
func validVersion() *Version {
	return &Version{
		Time: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
		Files: []File{
			{Name: archive.TranscriptName, SHA256: testHash, Size: 10},
			{Name: archive.HistoryName, SHA256: testHash, Size: 0},
			{Name: "session/subagents/agent-1.jsonl", SHA256: testHash, Size: 4},
		},
		Pieces: []Piece{
			{Name: testPiece, SHA256: testHash, Size: 8, Ranges: []Range{
				{File: 0, Offset: 6, Length: 4},
				{File: 2, Offset: 0, Length: 4},
			}},
			{Name: strings.Repeat("d2", 16), SHA256: testHash, Size: 6, Ranges: []Range{
				{File: 0, Offset: 0, Length: 6},
			}},
		},
	}
}

func validHead(k Key) Head {
	older := ownPieces(*validVersion(), "a5", "b6")
	older.Reason = "conflict"
	pending := ownPieces(*validVersion(), "e3", "f4")
	return Head{
		Version:   HeadVersion,
		Entry:     entryOf(k),
		Agent:     "TEST-agent",
		SessionID: "TEST-session",
		Rel:       "TEST-project/TEST-session.jsonl",
		Current:   validVersion(),
		Pending:   &pending,
		Older:     []Version{older},
		Retired:   []Retired{{Name: strings.Repeat("77", 16), At: time.Unix(0, 0).UTC()}},
	}
}

func deletedHead(k Key) Head {
	return Head{Version: HeadVersion, Entry: entryOf(k), Agent: "TEST-agent", SessionID: "TEST-session", Deleted: true}
}

// sealRaw stores v without the checks of EncodeHead, as a hostile or faulty
// writer would.
func sealRaw(t *testing.T, k Key, v any) []byte {
	t.Helper()
	plain, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return seal(t, k, plain)
}

func TestHead_RoundTrip(t *testing.T) {
	k := newTestKey(t)
	full := validHead(k)
	full.AgentVersion, full.Title, full.LastPrompt = "TEST-1", "CANARY-title\x1b[31m", "CANARY-prompt"
	full.PaneName, full.TabName, full.Note = "TEST-pane", "TEST-tab", "CANARY-note"
	full.CWD, full.OS, full.Branch, full.Repo = "/TEST", "TEST-os", "TEST-branch", "host:a/b.git"
	full.Plugin, full.Options = "TEST-plugin", []string{"TEST-option"}
	full.Owner, full.PreviousOwner = &PC{ID: "TEST-1", Name: "TEST-pc"}, &PC{ID: "TEST-2", Name: "TEST-old"}
	full.Seq, full.WriteID, full.Written = 7, "TEST-write", time.Unix(0, 0).UTC()

	for name, h := range map[string]Head{"full": full, "deleted": deletedHead(k)} {
		t.Run(name, func(t *testing.T) {
			sealed, err := EncodeHead(k, h)
			if err != nil {
				t.Fatalf("EncodeHead: %v", err)
			}
			got, err := DecodeHead(k, entryOf(k), sealed)
			if err != nil {
				t.Fatalf("DecodeHead: %v", err)
			}
			if !reflect.DeepEqual(got, h) {
				t.Errorf("got %+v, want %+v", got, h)
			}
		})
	}
}

// The stored names are part of the format: a rename loses data of older heads.
func TestHead_JSONNames(t *testing.T) {
	h := validHead(newTestKey(t))
	h.AgentVersion, h.LastPrompt, h.PaneName, h.TabName = "x", "x", "x", "x"
	h.PreviousOwner = &PC{}
	plain, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, name := range []string{
		"version", "entry", "session_id", "agent_version", "last_prompt", "pane_name", "tab_name",
		"previous_owner", "write_id", "current", "pending", "older", "retired",
		"sha256", "ranges", "file", "offset", "length",
	} {
		if !strings.Contains(string(plain), `"`+name+`":`) {
			t.Errorf("no JSON name %q", name)
		}
	}
}

func TestDecodeHead_WrongEntry(t *testing.T) {
	k := newTestKey(t)
	sealed, err := EncodeHead(k, validHead(k))
	if err != nil {
		t.Fatalf("EncodeHead: %v", err)
	}
	if _, err := DecodeHead(k, strings.Repeat("cd", 32), sealed); !errors.Is(err, ErrWrongEntry) {
		t.Fatalf("got %v, want ErrWrongEntry", err)
	}
}

func TestDecodeHead_Newer(t *testing.T) {
	k := newTestKey(t)
	// A field with another type, as a newer format can have.
	sealed := sealRaw(t, k, map[string]any{"version": 2, "entry": 5})
	if _, err := DecodeHead(k, entryOf(k), sealed); !errors.Is(err, ErrNewerFormat) {
		t.Errorf("DecodeHead: got %v, want ErrNewerFormat", err)
	}
	h := validHead(k)
	h.Version = 2
	if _, err := EncodeHead(k, h); !errors.Is(err, ErrNewerFormat) {
		t.Errorf("EncodeHead: got %v, want ErrNewerFormat", err)
	}
}

func TestDecodeHead_UnknownField(t *testing.T) {
	k := newTestKey(t)
	sealed := sealRaw(t, k, map[string]any{
		"version": 1, "entry": entryOf(k), "agent": "TEST-agent", "session_id": "TEST-session",
		"deleted": true, "test_later_field": 1,
	})
	if _, err := DecodeHead(k, entryOf(k), sealed); err != nil {
		t.Fatalf("DecodeHead: %v", err)
	}
}

func TestDecodeHead_NotJSON(t *testing.T) {
	k := newTestKey(t)
	for _, plain := range []string{
		"",
		"CANARY",
		// Valid but for the type of one field.
		`{"version":1,"deleted":true,"agent":"TEST-agent","session_id":"TEST-session","entry":"` + entryOf(k) + `","seq":"x"}`,
	} {
		if _, err := DecodeHead(k, entryOf(k), seal(t, k, []byte(plain))); !errors.Is(err, ErrDamaged) {
			t.Errorf("%q: got %v, want ErrDamaged", plain, err)
		}
	}
}

func TestDecodeHead_RefusesBadContent(t *testing.T) {
	k := newTestKey(t)
	// The cases below start from these, so they must pass.
	for _, h := range []Head{validHead(k), deletedHead(k)} {
		if _, err := DecodeHead(k, entryOf(k), sealRaw(t, k, h)); err != nil {
			t.Fatalf("the valid head is refused: %v", err)
		}
	}

	type change func(h *Head)
	// name changes the empty file, which has no range.
	name := func(s string) change {
		return func(h *Head) { h.Current.Files[1].Name = s }
	}
	cases := map[string]change{
		"format version 0": func(h *Head) { h.Version = 0 },

		"name up":               name("../x"),
		"name absolute":         name("/x"),
		"name drive":            name(`C:\x`),
		"name backslash":        name(`a\b`),
		"name colon":            name("a:b"),
		"name NUL byte":         name("a\x00b"),
		"name control":          name("a\nb"),
		"name delete character": name("a\x7fb"),
		"name device":           name("CON"),
		"name device extension": name("a/NUL.txt"),
		"name device space":     name("aux .txt"),
		"name port":             name("a/com1.log"),
		"name superscript port": name("LPT¹"),
		"name final dot":        name("x."),
		"name final space":      name("x "),
		"name dot part":         name("a/./b"),
		"name double slash":     name("a//b"),
		"name trailing slash":   name("a/"),
		"name empty":            name(""),
		"two equal names":       name(archive.TranscriptName),
		"names differ in case":  name("SESSION.jsonl"),
		"bad name in pending":   func(h *Head) { h.Pending.Files[1].Name = "../x" },
		"bad name in older":     func(h *Head) { h.Older[0].Files[1].Name = "../x" },
		"rel up":                func(h *Head) { h.Rel = "../x" },
		"rel empty":             func(h *Head) { h.Rel = "" },
		"unknown reason":        func(h *Head) { h.Current.Reason = "TEST" },
		"file hash short":       func(h *Head) { h.Current.Files[0].SHA256 = "0f" },
		"file hash upper":       func(h *Head) { h.Current.Files[0].SHA256 = strings.ToUpper(testHash) },
		"piece hash not hex":    func(h *Head) { h.Current.Pieces[0].SHA256 = strings.Repeat("g", 64) },
		"piece name short":      func(h *Head) { h.Current.Pieces[0].Name = "c1" },
		"piece name path":       func(h *Head) { h.Current.Pieces[0].Name = "../" + testPiece[3:] },
		"retired name path":     func(h *Head) { h.Retired[0].Name = "../" + testPiece[3:] },
		"deleted retired path":  func(h *Head) { *h = deletedHead(k); h.Retired = []Retired{{Name: "../x"}} },
		"deleted bad rel":       func(h *Head) { *h = deletedHead(k); h.Rel = "../x" },
		"deleted with current":  func(h *Head) { *h = deletedHead(k); h.Current = validVersion() },
		"deleted with pending":  func(h *Head) { *h = deletedHead(k); h.Pending = validVersion() },
		"deleted with older":    func(h *Head) { *h = deletedHead(k); h.Older = []Version{*validVersion()} },
		"piece size too large":  func(h *Head) { h.Current.Pieces[0].Size = 9 },
		"piece size too small":  func(h *Head) { h.Current.Pieces[0].Size = 7 },
		"file index negative":   func(h *Head) { h.Current.Pieces[0].Ranges[0].File = -1 },
		"file index past end":   func(h *Head) { h.Current.Pieces[0].Ranges[0].File = 3 },
		"empty range": func(h *Head) {
			p := &h.Current.Pieces[0]
			p.Ranges = append(p.Ranges, Range{File: 1})
		},
		// The piece size follows the range, so that only the file is wrong.
		"gap in the middle": func(h *Head) {
			h.Current.Pieces[1].Ranges[0].Length, h.Current.Pieces[1].Size = 5, 5
		},
		"gap at the end": func(h *Head) {
			h.Current.Pieces[0].Ranges[0].Length, h.Current.Pieces[0].Size = 3, 7
		},
		"overlap": func(h *Head) {
			h.Current.Pieces[1].Ranges[0].Length, h.Current.Pieces[1].Size = 7, 7
		},
		"gap in older":        func(h *Head) { h.Older[0].Pieces = h.Older[0].Pieces[:1] },
		"file without ranges": func(h *Head) { h.Current.Files[1].Size = 1 },

		"file is also a folder": name("session/subagents"),
		"folder in other case":  name("SESSION/Subagents"),
		// "subagents.txt" sorts between the two as plain text.
		"folder with a name between": func(h *Head) {
			h.Current.Files[1].Name = "session/subagents"
			h.Current.Files = append(h.Current.Files, File{Name: "session/subagents.txt", SHA256: testHash})
		},
		"piece twice in one version": func(h *Head) {
			empty := Piece{Name: testPiece[:30] + "00", SHA256: testHash}
			h.Current.Pieces = append(h.Current.Pieces, empty, empty)
		},
		"shared piece with other hash": func(h *Head) {
			p := &h.Older[0].Pieces[0]
			p.Name, p.SHA256 = h.Current.Pieces[0].Name, strings.Repeat("1e", 32)
		},
		// Older piece 1 holds 6 bytes, current piece 0 holds 8.
		"shared piece with other size": func(h *Head) { h.Older[0].Pieces[1].Name = h.Current.Pieces[0].Name },
		"retired piece in current":     func(h *Head) { h.Retired[0].Name = h.Current.Pieces[0].Name },
		"retired piece in pending":     func(h *Head) { h.Retired[0].Name = h.Pending.Pieces[0].Name },
		"retired piece in older":       func(h *Head) { h.Retired[0].Name = h.Older[0].Pieces[0].Name },
		"retired twice":                func(h *Head) { h.Retired = append(h.Retired, h.Retired[0]) },
		"deleted retired twice": func(h *Head) {
			*h = deletedHead(k)
			h.Retired = []Retired{{Name: testPiece}, {Name: testPiece}}
		},
		"agent empty":      func(h *Head) { h.Agent, h.Entry = "", k.EntryName("", h.SessionID) },
		"session id empty": func(h *Head) { h.SessionID, h.Entry = "", k.EntryName(h.Agent, "") },
		"deleted agent empty": func(h *Head) {
			*h = deletedHead(k)
			h.Agent, h.Entry = "", k.EntryName("", h.SessionID)
		},
		"deleted session id empty": func(h *Head) {
			*h = deletedHead(k)
			h.SessionID, h.Entry = "", k.EntryName(h.Agent, "")
		},

		// Pending may have gaps, so only the check named can refuse these.
		"overlap in pending": func(h *Head) {
			h.Pending.Pieces[1].Ranges[0].Length, h.Pending.Pieces[1].Size = 7, 7
		},
		"range outside its file": func(h *Head) { h.Pending.Pieces[0].Ranges[0].Offset = 7 },
		"range offset negative":  func(h *Head) { h.Pending.Pieces[1].Ranges[0].Offset = -1 },
		"range end overflows":    func(h *Head) { h.Pending.Pieces[0].Ranges[0].Offset = math.MaxInt64 },
		// The sum still fits the piece size.
		"range length negative": func(h *Head) {
			p := &h.Pending.Pieces[1]
			p.Ranges, p.Size = append(p.Ranges, Range{File: 0, Offset: 7, Length: -1}), 5
		},
		"file size negative": func(h *Head) { h.Pending.Files[1].Size = -1 },
		"file size huge":     func(h *Head) { h.Pending.Files[1].Size = 1<<40 + 1 },
		"piece size huge": func(h *Head) {
			h.Pending.Files[0].Size, h.Pending.Files[2].Size = 1<<40, 1<<40
			h.Pending.Pieces = []Piece{{Name: testPiece[:30] + "00", SHA256: testHash, Size: 2 << 40, Ranges: []Range{
				{File: 0, Length: 1 << 40},
				{File: 2, Length: 1 << 40},
			}}}
		},
	}
	for label, apply := range cases {
		t.Run(label, func(t *testing.T) {
			h := validHead(k)
			apply(&h)
			// Under its own name, so that a changed entry is not ErrWrongEntry.
			if _, err := DecodeHead(k, h.Entry, sealRaw(t, k, h)); !errors.Is(err, ErrDamaged) {
				t.Errorf("DecodeHead: got %v, want ErrDamaged", err)
			}
			if _, err := EncodeHead(k, h); !errors.Is(err, ErrDamaged) {
				t.Errorf("EncodeHead: got %v, want ErrDamaged", err)
			}
		})
	}
}

func TestEncodeHead_Accepts(t *testing.T) {
	k := newTestKey(t)
	cases := map[string]func(h *Head){
		"pending with a gap":    func(h *Head) { h.Pending.Pieces = h.Pending.Pieces[:1] },
		"pending with no piece": func(h *Head) { h.Pending.Pieces = nil },
		"names like devices": func(h *Head) {
			h.Current.Files[1].Name = "session/console.nul/COM10/com/.hidden"
		},
		"largest size":                     func(h *Head) { h.Pending.Files[1].Size = 1 << 40 },
		"a name that starts like a folder": func(h *Head) { h.Current.Files[1].Name = "session/sub" },
		"a piece shared by two versions": func(h *Head) {
			h.Older[0].Pieces[0].Name = h.Current.Pieces[0].Name
		},
	}
	for label, apply := range cases {
		t.Run(label, func(t *testing.T) {
			h := validHead(k)
			apply(&h)
			sealed, err := EncodeHead(k, h)
			if err != nil {
				t.Fatalf("EncodeHead: %v", err)
			}
			if _, err := DecodeHead(k, entryOf(k), sealed); err != nil {
				t.Fatalf("DecodeHead: %v", err)
			}
		})
	}
}

// The entry name of a head must be the one of the session inside it.
func TestHead_EntryOfAnotherSession(t *testing.T) {
	k := newTestKey(t)
	for label, apply := range map[string]func(h *Head){
		"other agent":      func(h *Head) { h.Agent = "TEST-other" },
		"other session":    func(h *Head) { h.SessionID = "TEST-other" },
		"short entry":      func(h *Head) { h.Entry = "ab" },
		"upper-case entry": func(h *Head) { h.Entry = strings.ToUpper(h.Entry) },
	} {
		t.Run(label, func(t *testing.T) {
			h := validHead(k)
			apply(&h)
			// Under its own name, so that only the session inside disagrees.
			if _, err := DecodeHead(k, h.Entry, sealRaw(t, k, h)); !errors.Is(err, ErrWrongEntry) {
				t.Errorf("DecodeHead: got %v, want ErrWrongEntry", err)
			}
			if _, err := EncodeHead(k, h); !errors.Is(err, ErrWrongEntry) {
				t.Errorf("EncodeHead: got %v, want ErrWrongEntry", err)
			}
		})
	}
}

// Characters that Windows cannot write, but that lead nowhere.
func TestHead_RoundTripLinuxNames(t *testing.T) {
	k := newTestKey(t)
	h := validHead(k)
	h.Current.Files[1].Name = `session/a<b>c"d|e?f*g`
	h.Rel = `TEST<>"|?*/TEST.jsonl`
	sealed, err := EncodeHead(k, h)
	if err != nil {
		t.Fatalf("EncodeHead: %v", err)
	}
	got, err := DecodeHead(k, entryOf(k), sealed)
	if err != nil {
		t.Fatalf("DecodeHead: %v", err)
	}
	if !reflect.DeepEqual(got, h) {
		t.Errorf("got %+v, want %+v", got, h)
	}
}

func TestEncodeHead_RefusesSessionNotUTF8(t *testing.T) {
	k := newTestKey(t)
	for label, apply := range map[string]func(h *Head){
		"agent":      func(h *Head) { h.Agent = "CANARY-\xff" },
		"session id": func(h *Head) { h.SessionID = "CANARY-\xff" },
	} {
		h := validHead(k)
		apply(&h)
		h.Entry = k.EntryName(h.Agent, h.SessionID)
		if _, err := EncodeHead(k, h); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: got %v, want ErrDamaged", label, err)
		}
	}
}

// JSON replaces such bytes, so only EncodeHead can see them.
func TestEncodeHead_RefusesNameNotUTF8(t *testing.T) {
	k := newTestKey(t)
	h := validHead(k)
	h.Current.Files[1].Name = "CANARY-\xff"
	if _, err := EncodeHead(k, h); !errors.Is(err, ErrDamaged) {
		t.Fatalf("got %v, want ErrDamaged", err)
	}
}

func TestEncodeHead_TooLarge(t *testing.T) {
	k := newTestKey(t)
	h := validHead(k)
	h.Note = strings.Repeat("x", 64<<20)
	if _, err := EncodeHead(k, h); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}

func TestCleanRepoURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://CANARY-user:CANARY-pass@host/a/b.git?x=1": "https://host/a/b.git",
		"https://host/a/b.git#CANARY":                      "https://host/a/b.git",
		"https://CANARY-token@host:8443/a/b.git\n":         "https://host:8443/a/b.git",
		"ssh://git@host/a/b.git":                           "ssh://host/a/b.git",
		"git@host:a/b.git":                                 "host:a/b.git",
		"host:a/b.git?CANARY":                              "host:a/b.git",
		// A password with a character that should have been escaped.
		"https://CANARY-user:12/CANARY@host/a.git": "",
		"https://CANARY-user:12?CANARY@host/a.git": "",
		"https://CANARY-user:12#CANARY@host/a.git": "",
		"https://CANARY-user:pa/ss@host/a.git":     "",
		"CANARY-user:CANARY-pass@host:a/b.git":     "",

		"::":                  "",
		"":                    "",
		"host":                "",
		"host:":               "",
		"https://":            "",
		"file:///TEST/repo":   "",
		"/TEST/repo":          "",
		`C:\TEST\repo`:        "",
		"C:/TEST/repo":        "",
		"./TEST:repo":         "",
		"ext::CANARY-command": "",
		"x::https://CANARY-u:CANARY-p@host/a.git": "",
	} {
		if got := CleanRepoURL(raw); got != want {
			t.Errorf("CleanRepoURL(%q) = %q, want %q", raw, got, want)
		}
	}
}
