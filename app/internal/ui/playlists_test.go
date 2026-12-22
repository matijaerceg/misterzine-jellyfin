package ui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"plexcrt/internal/gfx"
	"plexcrt/internal/input"
	"plexcrt/internal/jellyfin"
)

func TestBrowsePlaylistKeepsFilteredOrderAndParentSelection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Items":
			io.WriteString(w, `{"TotalRecordCount":3,"Items":[
				{"Id":"first","Type":"Playlist","MediaType":"Video","Name":"First"},
				{"Id":"songs","Type":"Playlist","MediaType":"Audio","Name":"Songs"},
				{"Id":"double","Type":"Playlist","MediaType":"Video","Name":"Double feature"}]}`)
		case "/Playlists/double/Items":
			// Jellyfin listings do not name a title's library, so the hidden
			// library setting has nothing to match here; a trailer stands in
			// for an entry the app leaves out.
			io.WriteString(w, `{"TotalRecordCount":5,"Items":[
				{"Id":"ep","Type":"Episode","Name":"Arrival","SeriesName":"Series","ParentIndexNumber":1,"IndexNumber":2},
				{"Id":"wide","Type":"Movie","Name":"Widescreen","Width":1920,"Height":817},
				{"Id":"film","Type":"Movie","Name":"Feature"},
				{"Id":"clip","Type":"Trailer","Name":"Trailer"},
				{"Id":"ep","Type":"Episode","Name":"Arrival","SeriesName":"Series","ParentIndexNumber":1,"IndexNumber":2}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a, root := outageTestApp()
	a.Cfg = &Config{FourThree: true, HiddenLibraries: []string{"hidden"}}
	a.Client = queueTestClient(srv.URL, "user")

	a.OpenPlaylists()
	settleServerRequest(t, a)
	catalogue := a.top().(*playlistBrowser)
	now := time.Now()
	a.key(input.Event{Key: input.Down}, now)
	a.key(input.Event{Key: input.Enter}, now)
	settleServerRequest(t, a)
	list := a.top().(*playlistBrowser)
	want := []string{"Play all", "Shuffle", "S1E2  Arrival", "Feature", "S1E2  Arrival"}
	if list.rows() != len(want) {
		t.Fatalf("got %d rows, want %d", list.rows(), len(want))
	}
	for i, label := range want {
		if got := list.rowTitle(i); got != label {
			t.Errorf("row %d = %q, want %q", i, got, label)
		}
	}
	a.key(input.Event{Key: input.Up}, now)
	if list.cur != len(want)-1 {
		t.Fatal("Up from Play all should reach the last video")
	}
	a.forEachItem("ep", func(it *jellyfin.Item) { it.ViewCount = 1 })
	if list.items[0].ViewCount != 1 || list.items[2].ViewCount != 1 {
		t.Fatal("both appearances of the episode should update after playback")
	}
	a.key(input.Event{Key: input.Back}, now)
	if a.top() != catalogue || catalogue.rowTitle(catalogue.cur) != "Double feature" {
		t.Fatal("Back lost the selected playlist")
	}
	a.key(input.Event{Key: input.Back}, now)
	if a.top() != root {
		t.Fatal("Back did not leave playlists")
	}
}

func TestSavedPlaylistDetailResumesEditedQueueAtStoppedOccurrence(t *testing.T) {
	r := newVersionRig(t, 375)
	a := r.a
	a.T = gfx.NewTextCache(0, nil)
	film, episode := r.item(t, "film"), r.item(t, "ep1")
	list := &jellyfin.Item{ID: "friday", Type: "playlist", Title: "Friday"}
	page := &playlistBrowser{app: a, list: list, items: []*jellyfin.Item{film, episode, film}, cur: playlistActions + 2}
	a.Push(page)
	a.key(input.Event{Key: input.Enter}, time.Now())
	r.pick(t, 2)
	page.syncResume()
	if page.cur != 0 || page.rowTitle(0) != "Resume playlist at 6:15" || page.footer() != "3. Title film" {
		t.Fatalf("returned to row %d, %q, footer %q", page.cur, page.rowTitle(0), page.footer())
	}
	if page.rowTitle(1) != "Play all" || page.rowTitle(2) != "Shuffle" {
		t.Fatal("starting a fresh lineup is missing from the resumable playlist")
	}
	a.enqueueItem(episode, false)
	q := a.sessionQueue()
	a.Pop()
	// The saved playlist may have been edited on Jellyfin since the stop.
	// Reopening still resumes the lineup and edition that actually played.
	reopened := &playlistBrowser{app: a, list: list, items: []*jellyfin.Item{episode}}
	reopened.syncResume()
	a.Push(reopened)
	a.key(input.Event{Key: input.Enter}, time.Now())
	if q.index != 2 || q.offset != 375 || len(q.items) != 4 || q.items[3] != episode || !sameSources(r.playedSources(), "film-13", "film-13") {
		t.Fatalf("resume played %v; queue index %d at %d, length %d", r.playedSources(), q.index, q.offset, len(q.items))
	}
	if !strings.Contains(r.logs.String(), "play Title film (film) at 375") {
		t.Fatal("saved playlist resumed from the wrong time")
	}
}

func TestSavedPlaylistResumeFollowsVisibilityChanges(t *testing.T) {
	r := newVersionRig(t, 375)
	a := r.a
	a.T = gfx.NewTextCache(0, nil)
	film, next := r.item(t, "film"), r.item(t, "film2")
	film.Library, next.Library = "1", "2"
	a.playSavedPlaylist("saved", []*jellyfin.Item{film, next, film}, 0, false)
	r.pick(t, 1)
	a.takeFresh(film, r.item(t, "film")) // detail response omits the library
	a.enqueueItem(next, false)
	a.Cfg.SetLibraryHidden("1", true)
	a.librariesChanged()
	q := a.sessionQueue()
	page := &playlistBrowser{app: a, list: &jellyfin.Item{ID: "saved"}, items: []*jellyfin.Item{next}}
	page.syncResume()
	if page.resume == nil || page.rowTitle(0) != "Continue playlist" || !slices.Equal(q.items, []*jellyfin.Item{next, next}) ||
		!q.manuallyAdded(1) || q.started || q.startOffset(0) != 0 {
		t.Fatal("hiding the stopped film should keep only the visible lineup with its local additions")
	}
	a.Push(page)
	a.key(input.Event{Key: input.Enter}, time.Now())
	r.pick(t, 1)
	if !sameSources(r.playedSources(), "film-12", "film2-12") || !strings.Contains(r.logs.String(), "play Title film2 (film2) at 0") {
		t.Fatalf("reopened playlist played a hidden film or reused its time: %v", r.playedSources())
	}
	a.Cfg.FourThree = true
	a.Reconfigured()
	page.syncResume()
	if q.hasLineup() || page.resume != nil {
		t.Fatal("an entirely filtered queue still offered Resume")
	}
}

func TestSavedPlaylistResumeBelongsToActiveUserAndList(t *testing.T) {
	a := &App{Client: queueTestClient("", "user")}
	q := a.sessionQueue()
	item := &jellyfin.Item{Type: "movie", Title: "Feature"}
	p := &playlistBrowser{app: a, list: &jellyfin.Item{ID: "one"}}
	q.reset([]*jellyfin.Item{item}, 0, queueMode{playlist: true, playlistKey: "one"})
	p.syncResume()
	if p.rows() != 1 || p.resume != q {
		t.Fatal("a retained lineup should remain playable even when the saved list is empty")
	}
	q.reset([]*jellyfin.Item{item}, 0, queueMode{playlist: true, playlistKey: "two"})
	p.syncResume()
	if p.rows() != 0 || p.resume != nil {
		t.Fatal("another playlist with the same video offered Resume")
	}
	q.reset([]*jellyfin.Item{item}, 0, queueMode{playlist: true, playlistKey: "one"})
	p.syncResume()
	q.clear()
	p.syncResume()
	if p.resume != nil {
		t.Fatal("cleared queue still offered Resume")
	}
	q.reset([]*jellyfin.Item{item}, 0, queueMode{playlist: true, playlistKey: "one"})
	p.syncResume()
	a.Client = queueTestClient("", "other-user")
	p.syncResume()
	if p.resume != nil {
		t.Fatal("new user inherited an old playlist resume")
	}
}

func TestLongPlaylistNamesShowSuffixAndOpenInFull(t *testing.T) {
	a := betaTestApp(t)
	base := strings.Repeat("Weekend matinee at Harbor Hall ", 4)
	movies := &jellyfin.Item{Title: base + "Features"}
	shorts := &jellyfin.Item{Title: base + "Shorts"}
	p := &playlistBrowser{app: a, items: []*jellyfin.Item{movies, shorts}, cur: 1}
	a.Push(p)
	f := a.F.Body
	for _, it := range p.items {
		label := fitPlaylistName(f, it.Title, MenuWidth)
		if f.Width(label) > MenuWidth || !strings.HasSuffix(label, strings.TrimPrefix(it.Title, base)) {
			t.Errorf("catalogue shortened %q to %q", it.Title, label)
		}
	}
	for _, screen := range []*playlistBrowser{p, {app: a, list: shorts}} {
		if screen != p {
			a.Push(screen)
		}
		a.key(input.Event{Key: input.Right}, time.Now())
		text, ok := a.top().(*FullText)
		if !ok || strings.Join(text.lines, " ") != shorts.Title {
			t.Fatal("Right did not expose the complete selected playlist name")
		}
		a.key(input.Event{Key: input.Back}, time.Now())
		if a.top() != screen || p.cur != 1 {
			t.Fatal("leaving the name lost the selected playlist")
		}
	}
	unbroken := strings.Repeat("Archive", 100)
	lines := playlistNameLines(f, unbroken, SafeW)
	if strings.Join(lines, "") != unbroken {
		t.Fatal("a long name without spaces lost characters")
	}
	for _, line := range lines {
		if f.Width(line) > SafeW {
			t.Fatal("full name escaped the visible area")
		}
	}
}

func TestPlaylistEpisodeRowLeavesSeriesInFooter(t *testing.T) {
	f := appFonts()
	it := &jellyfin.Item{Type: "episode", Title: "Arrival", Season: 4, Index: 12,
		SeriesTitle: "The Long Adventures" + strings.Repeat(" of Mystery Valley", 8)}
	p := &playlistBrowser{list: &jellyfin.Item{}, items: []*jellyfin.Item{it}, cur: playlistActions}
	if row := f.Body.Fit(p.rowTitle(p.cur), MenuWidth); row != "S4E12  Arrival" {
		t.Fatalf("episode title in the CRT row = %q", row)
	}
	footer := f.SmallBold.Fit(p.footer(), MenuWidth)
	if !strings.Contains(footer, "OK to play from here") || !strings.Contains(footer, "The Long Adventures") || !strings.HasSuffix(footer, "...") {
		t.Fatalf("footer with a long show title = %q", footer)
	}
}

func TestBrowsePlaylistRetryEmptyCatalogue(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
	}))
	defer srv.Close()
	a, root := outageTestApp()
	a.Client = queueTestClient(srv.URL, "user")
	a.Client.Retries = 0 // the client's own retries would hide the outage
	a.OpenPlaylists()
	settleServerRequest(t, a)
	if req, ok := a.top().(*serverRequest); !ok || !req.failed {
		t.Fatal("unavailable server did not offer retry")
	}
	a.key(input.Event{Key: input.Enter}, time.Now())
	settleServerRequest(t, a)
	list := a.top().(*playlistBrowser)
	a.key(input.Event{Key: input.Enter}, time.Now())
	if a.top() != list || list.rows() != 0 {
		t.Fatal("an empty catalogue should stay in place until Back")
	}
	a.key(input.Event{Key: input.Back}, time.Now())
	if a.top() != root {
		t.Fatal("Back did not leave the empty catalogue")
	}
}
