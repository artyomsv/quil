package tui

import (
	"fmt"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/artyomsv/quil/internal/config"
)

// lfPaste delivers a terminal paste through Update and returns the new Model.
func lfPaste(t *testing.T, m Model, text string) Model {
	t.Helper()
	next, _ := m.Update(tea.PasteMsg{Content: text})
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want Model", next)
	}
	return got
}

// lfPasteDir pastes into the focused directory browser through the function
// Update calls. These fixtures are bare Models, without the state the rest of
// Update reads.
func lfPasteDir(t *testing.T, m Model, text string) Model {
	t.Helper()
	if spent, _ := m.pasteIntoListFilter(text); !spent {
		t.Fatalf("the directory browser handed the paste %q back to the pane", text)
	}
	return m
}

// lfNoPaneInput fails when anything was queued for the pane behind the list.
func lfNoPaneInput(t *testing.T, m Model) {
	t.Helper()
	select {
	case in := <-m.inputCh:
		t.Fatalf("the paste reached the pane behind the list: %q", in.data)
	default:
	}
}

// A paste in a list whose filter was not started with "/" starts it. It used
// to be typed into the pane behind the dialog.
func TestPaste_ListNotFiltering_StartsTheFilter(t *testing.T) {
	base, _ := inputOrderTestModel(t, "pane-1", true)
	m := *base
	m.cfg = config.Default()
	m.initKeymap()
	m.dialog = dialogCommandHistory
	m.history = historyModel(3, 100, 40).history
	m.width, m.height = 100, 40
	m.listFilterOwner = m.listFilterScope()

	// An empty paste is how a terminal reports an image on the clipboard.
	m = lfPaste(t, m, "")
	lfNoPaneInput(t, m)
	if m.listFilter != (listFilter{}) {
		t.Errorf("filter = %+v after an empty paste, want it not started", m.listFilter)
	}

	m = lfPaste(t, m, "entry002\r")
	lfNoPaneInput(t, m)
	if !m.listFilter.typing || m.listFilter.query != "entry002" {
		t.Errorf("filter = %+v, want typing with entry002", m.listFilter)
	}
	if m.history.cursor != 2 {
		t.Errorf("cursor = %d, want the one matching entry (2)", m.history.cursor)
	}
}

// A list that is still loading cannot be filtered, and the paste must still
// not reach the pane.
func TestPaste_ListLoading_IsDropped(t *testing.T) {
	base, _ := inputOrderTestModel(t, "pane-1", true)
	m := *base
	m.cfg = config.Default()
	m.initKeymap()
	m.dialog = dialogCommandHistory
	m.history = historyModel(3, 100, 40).history
	m.history.loading = true
	m.width, m.height = 100, 40
	m.listFilterOwner = m.listFilterScope()

	m = lfPaste(t, m, "rm\r")
	lfNoPaneInput(t, m)
	if m.listFilter != (listFilter{}) {
		t.Errorf("filter = %+v, want it not started while loading", m.listFilter)
	}
}

// Backspace on an empty filter goes up one folder and keeps filtering.
func TestDirBrowseFilter_BackspaceOnEmptyQueryGoesUp(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			m = lfPress(t, lfType(t, m, "rep"), "/")
			// The listing for repos is on its way: up would be counted from the
			// old folder.
			m = lfPress(t, m, "backspace")
			if m.browse.child != "repos" {
				t.Fatalf("browse = %+v, Backspace replaced the pending request", m.browse)
			}
			m = lfLand(t, m, "/home/u/repos", "quil")
			m = lfPress(t, m, "backspace")
			// lfLand reports /home as the parent of every level.
			if !m.browse.pending || m.browse.path != "/home" || m.browse.child != "" {
				t.Fatalf("browse = %+v, want a request for the parent /home", m.browse)
			}
			if !m.listFilter.typing {
				t.Error("Backspace left filter mode")
			}
		})
	}
}

// "../" goes up, typed and pasted.
func TestDirBrowseFilter_DotDotGoesUp(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		t.Run(name, func(t *testing.T) {
			typed := lfPress(t, lfType(t, m, ".."), "/")
			if !typed.browse.pending || typed.browse.path != "/home" || typed.browse.child != "" {
				t.Fatalf("typed: browse = %+v, want a request for /home", typed.browse)
			}
			if !typed.listFilter.typing || typed.listFilter.query != "" {
				t.Errorf("typed: filter = %+v, want still typing with an empty query", typed.listFilter)
			}

			for _, text := range []string{"..", "../"} {
				pasted := lfPasteDir(t, m, text)
				if !pasted.browse.pending || pasted.browse.path != "/home" || pasted.browse.child != "" {
					t.Errorf("pasted %q: browse = %+v, want a request for /home", text, pasted.browse)
				}
			}

			// The name after "../" wins over the folder the browser came from.
			m = lfPasteDir(t, m, "../v")
			m = lfLand(t, m, "/home", "u", "uv", "v")
			if got := m.cwdBrowseEntries[m.cwdBrowseCursor]; got != "v" {
				t.Errorf("cursor on %q after ../v, want v", got)
			}
		})
	}
}

// "./" names the folder on screen, not the first name that holds a dot.
func TestDirBrowseFilter_DotSlashStays(t *testing.T) {
	m := lfBrowseDialogs(t)["project"]
	m.cwdBrowseEntries = []string{"..", ".cache", "repos"}
	if got := lfPress(t, lfType(t, m, "."), "/"); got.browse.pending || got.listFilter.query != "" {
		t.Errorf("browse = %+v, filter = %+v; want no request and an empty query", got.browse, got.listFilter)
	}
	if got := lfPasteDir(t, m, "./repos/"); got.browse.child != "repos" {
		t.Errorf("browse = %+v, want a request for repos", got.browse)
	}
}

// A pasted relative path walks from the folder on screen, the same as a typed
// one. It used to be sent whole, and the daemon resolved it against its own
// working directory.
func TestDirBrowsePaste_RelativePathWalksLikeTyping(t *testing.T) {
	for name, m := range lfBrowseDialogs(t) {
		for _, text := range []string{"repos/quil/internal", `repos\quil\internal`} {
			t.Run(name+" "+text, func(t *testing.T) {
				m := lfPasteDir(t, m, text)
				if m.browse.path != "/home/u" || m.browse.child != "repos" {
					t.Fatalf("browse = %+v, want child repos of /home/u", m.browse)
				}
				m = lfLand(t, m, "/home/u/repos", "quil", "quil-old")
				if m.browse.path != "/home/u/repos" || m.browse.child != "quil" {
					t.Fatalf("browse = %+v, want child quil of /home/u/repos", m.browse)
				}
				m = lfLand(t, m, "/home/u/repos/quil", "cmd", "internal")
				if got := fmt.Sprint(lfBrowseShown(m)); m.browse.pending || got != "[internal]" {
					t.Errorf("shown = %s (pending %v), want [internal] and no request", got, m.browse.pending)
				}
			})
		}
	}
}

// A path that says where it starts is still a jump.
func TestDirBrowsePaste_RootedPathJumps(t *testing.T) {
	for _, text := range []string{"/srv/work", "~", "~/repos", `C:\srv`, "d:/srv", `\\host\share`} {
		m := lfPasteDir(t, lfBrowseDialogs(t)["project"], text)
		if !m.browse.pending || m.browse.path != text || m.browse.child != "" {
			t.Errorf("paste %q: browse = %+v, want a jump to it", text, m.browse)
		}
		if m.listFilter != (listFilter{}) {
			t.Errorf("paste %q: filter = %+v, want none", text, m.listFilter)
		}
	}
	for _, text := range []string{"repos", "~repos", "a/b", "../a", "C:", "1:/a", ""} {
		if isRootedPath(text) {
			t.Errorf("isRootedPath(%q) = true, want false", text)
		}
	}
}

// Going up from a Windows drive shows the drive list without a request, so no
// listing lands to continue the walk.
func TestDirBrowsePaste_WalksThroughTheDriveList(t *testing.T) {
	m := lfBrowseDialogs(t)["project"]
	m.cwdBrowseDir, m.cwdBrowseParent = `C:\`, ""
	m.cwdBrowseRoots = []string{`C:\`, `D:\`}
	m = lfPasteDir(t, m, "../D:/")
	if !m.browse.pending || m.browse.path != `D:\` {
		t.Errorf("browse = %+v, want a request for the D drive", m.browse)
	}
}

// The recent-folder, git-repo and kube lists take the page and edge keys the
// other lists take.
func TestPickLists_PageAndEdgeKeys(t *testing.T) {
	var dirs []string
	for i := 0; i < 15; i++ {
		dirs = append(dirs, fmt.Sprintf("/work/d%02d", i))
	}
	check := func(t *testing.T, m Model, last int, cursor func(Model) int) {
		t.Helper()
		for _, step := range []struct {
			key  string
			want int
		}{
			{"pgdown", min(listPageRows, last)}, {"end", last}, {"pgdown", last},
			{"pgup", max(last-listPageRows, 0)}, {"home", 0}, {"pgup", 0},
		} {
			if m = lfPress(t, m, step.key); cursor(m) != step.want {
				t.Fatalf("%s: cursor %d, want %d", step.key, cursor(m), step.want)
			}
		}
	}
	pickCursor := func(m Model) int { return m.cwdBrowseCursor }
	// The last row of a pick list is "Browse…", at index len(dirs).
	t.Run("recent folders", func(t *testing.T) {
		m := recentPickModel(t, dirs)
		check(t, m, len(dirs), pickCursor)
		if m = lfPress(t, m, "pgdown"); m.cwdBrowseDir != dirs[listPageRows] {
			t.Errorf("cwdBrowseDir = %q, want the highlighted folder %q", m.cwdBrowseDir, dirs[listPageRows])
		}
	})
	t.Run("git repos in the setup dialog", func(t *testing.T) {
		check(t, repoPickModel(t, dirs), len(dirs), pickCursor)
	})
	t.Run("git repo picker", func(t *testing.T) {
		m := Model{dialog: dialogGitRepoPick, repoPickCandidates: dirs, width: 120, height: 40}
		check(t, m, len(dirs)-1, func(m Model) int { return m.dialogCursor })
	})
	t.Run("kube contexts", func(t *testing.T) {
		m := lfKubeModel(t)
		view := m.kubeView()
		check(t, m, view[len(view)-1], func(m Model) int { return m.kubeCursor })
	})
}

// Text that is not a path keeps its spaces: they join it to what is typed.
func TestDirBrowsePaste_PlainTextKeepsItsSpaces(t *testing.T) {
	m := lfPasteDir(t, lfType(t, lfBrowseDialogs(t)["project"], "my"), " folder")
	if m.listFilter.query != "my folder" {
		t.Errorf("query = %q, want %q", m.listFilter.query, "my folder")
	}
}

// The focused sidebar takes a paste, but not while a pane rename has the keys.
func TestPaste_SidebarFollowsTheKeys(t *testing.T) {
	m := lfSidebarModel(t)
	m.renamingPane = true
	if spent, _ := m.pasteIntoListFilter("x"); spent || m.listFilter != (listFilter{}) {
		t.Errorf("spent = %v, filter = %+v; want the paste left to the rename", spent, m.listFilter)
	}
	m.renamingPane = false
	if spent, _ := m.pasteIntoListFilter("x"); !spent || m.listFilter.query != "x" {
		t.Errorf("spent = %v, filter = %+v; want the paste in the filter", spent, m.listFilter)
	}
}
