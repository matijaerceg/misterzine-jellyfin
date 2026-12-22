package ui

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"plexcrt/internal/gfx"
	"plexcrt/internal/input"
	"plexcrt/internal/jellyfin"
)

func TestPlaylistPlaysFromSelectedOccurrence(t *testing.T) {
	r := newVersionRig(t, 1000)
	r.a.Cfg.NoAutoplay = true
	film, episode := r.item(t, "film"), r.item(t, "ep1")
	film.ViewOffset, episode.ViewOffset = 40, 80
	items := []*jellyfin.Item{film, episode, film, episode}
	r.a.PlayPlaylist(items, 2, false)
	r.pick(t, 1) // settle the first film's edition; the later title plays without asking
	if got := r.playedSources(); !sameSources(got, "film-12", "ep1-12") {
		t.Fatalf("played %v, want the second occurrence of the film and the following episode", got)
	}
	if len(r.a.sessionQueue().items) != 0 {
		t.Fatal("finishing the final occurrence should clear the queue")
	}
	logs := r.logs.String()
	for _, name := range []string{"Title film (film)", "Title ep1 (ep1)"} {
		if !strings.Contains(logs, "play "+name+" at 0") {
			t.Errorf("playlist did not start %s from the beginning:\n%s", name, logs)
		}
	}
}

func TestQueueResumesStoppedOccurrenceAfterServerMarksWatched(t *testing.T) {
	r := newVersionRig(t, 950)
	film, ep := r.item(t, "film"), r.item(t, "ep1")
	r.a.PlayPlaylist([]*jellyfin.Item{film, ep, film, ep}, 2, false)
	r.pick(t, 2)
	q := r.a.sessionQueue()
	if len(q.items) != 4 || !q.started || q.index != 2 || q.offset != 950 || film.ViewOffset != 0 {
		t.Fatalf("stopped occurrence %d at %d; title resume %d", q.index, q.offset, film.ViewOffset)
	}
	r.a.useVersion(film, "film-12")
	r.a.noteVersion(film, "film-12")
	r.a.takeFresh(film, r.item(t, "film"))
	if film.VersionID != "film-12" {
		t.Fatalf("browsed edition after refresh = %q", film.VersionID)
	}
	r.a.playSessionQueue(q.index)
	if !strings.Contains(r.logs.String(), "play Title film (film) at 950") || !sameSources(r.playedSources(), "film-13", "film-13") {
		t.Fatalf("queue resume lost the occurrence's position or version:\n%s", r.logs.String())
	}
}

func TestQueueManualChoicePrecedesSeasonAutoplay(t *testing.T) {
	r := newVersionRig(t, 1000)
	r.a.T = gfx.NewTextCache(0, nil)
	r.a.Cfg.NoAutoplay = true
	first, second, film := r.item(t, "ep1"), r.item(t, "ep2"), r.item(t, "film")
	q := r.a.sessionQueue()
	q.reset([]*jellyfin.Item{first, second}, 0, queueMode{})
	q.offset = 300
	film.ViewOffset = 400
	second.ViewOffset = 175
	r.a.enqueueItem(film, false)
	r.a.playSessionQueue(0)
	if _, ok := r.a.top().(*Chooser); ok {
		r.pick(t, 1)
	}
	if !sameSources(r.playedSources(), "ep1-12", "film-12") || !strings.Contains(r.logs.String(), "play Title film (film) at 0") {
		t.Fatalf("wanted the queued film from its beginning:\n%s", r.logs.String())
	}
	if q.index != 2 || q.items[q.index] != second || q.started || q.offset != 0 {
		t.Fatalf("implicit episode should wait for Play: index=%d started=%v offset=%d", q.index, q.started, q.offset)
	}
	r.a.openQueue()
	r.a.key(input.Event{Key: input.Enter}, time.Now())
	if ch := r.chooser(t); ch.items[ch.cur] != "Resume at 2:55" {
		t.Fatalf("the waiting episode offered %q", ch.items[ch.cur])
	}
	r.a.key(input.Event{Key: input.Enter}, time.Now())
	if _, ok := r.a.top().(*Chooser); ok {
		r.pick(t, 1)
	}
	if !strings.Contains(r.logs.String(), "play Title ep2 (ep2) at 175") {
		t.Fatalf("starting the waiting episode from Queue lost its Jellyfin resume point:\n%s", r.logs.String())
	}
}

func TestQueueVersionChoiceKeepsCurrentLineupUntilConfirmed(t *testing.T) {
	r := newVersionRig(t, 400)
	film, ep := r.item(t, "film"), r.item(t, "ep1")
	r.a.enqueueItem(ep, false)
	q := r.a.sessionQueue()
	r.a.PlayAt(film, 0)
	pickQueueAction(t, r.a, "Play now and keep queue")
	r.chooser(t)
	r.a.key(input.Event{Key: input.Back}, time.Now())
	if len(q.items) != 1 || q.items[0] != ep || q.started {
		t.Fatal("cancelling the new film replaced the queued episode")
	}
	r.a.PlayAt(film, 0)
	pickQueueAction(t, r.a, "Replace queue")
	r.chooser(t)
	r.pick(t, 1)
	if len(q.items) != 1 || q.items[0] != film || !q.started || q.offset != 400 {
		t.Fatal("starting the new film did not replace the lineup and remember its stop")
	}
}

func TestMovieDetailPlayResumeAndFromStartKeepQueuedFilms(t *testing.T) {
	r := newVersionRig(t, 950)
	a := r.a
	a.T = gfx.NewTextCache(0, nil)
	press := func(k input.Key) { a.key(input.Event{Key: k}, time.Now()) }
	for _, key := range []string{"film", "film2", "film"} {
		p := NewPreplay(a, r.item(t, key))
		a.Push(p)
		at := slices.IndexFunc(p.actions, func(label string) bool { return label == queueAction || label == addToQueue })
		if at < 0 {
			t.Fatalf("missing queue action for %s: %v", key, p.actions)
		}
		for i := p.cur; i < at; i++ {
			press(input.Down)
		}
		press(input.Enter)
		if _, ok := a.top().(*Chooser); ok {
			pickQueueAction(t, a, addToQueue)
		}
		press(input.Back)
	}
	// Reopening from a library supplies a different Item for the same film.
	p := NewPreplay(a, r.item(t, "film"))
	a.Push(p)
	press(input.Enter)
	if r.chooser(t).title != "Play which version?" {
		t.Fatal("Play on the head of the queue asked to replace it")
	}
	r.pick(t, 2)
	q := a.sessionQueue()
	if len(q.items) != 3 || q.index != 0 || q.items[1].ID != "film2" || q.items[2].ID != "film" {
		t.Fatalf("Play lost the original order or the later repeat: %+v", q)
	}
	if p.item.ViewOffset != 0 || p.actions[0] != "Resume from 15:50" {
		t.Fatalf("detail should show this occurrence's stop even after Jellyfin marked it watched: %v", p.actions)
	}
	press(input.Enter)
	if !strings.Contains(r.logs.String(), "play Title film (film) at 950") || !sameSources(r.playedSources(), "film-13", "film-13") {
		t.Fatal("detail Resume lost the stopped occurrence's position or edition")
	}
	press(input.Down)
	press(input.Enter)
	if r.chooser(t).title != "Play which version?" {
		t.Fatal("From start did not let the viewer choose an edition")
	}
	r.pick(t, 1)
	if !sameSources(r.playedSources(), "film-13", "film-13", "film-12") ||
		strings.Count(r.logs.String(), "play Title film (film) at 0") != 2 || len(q.items) != 3 {
		t.Fatalf("From start lost the queue or used the old timestamp:\n%s", r.logs.String())
	}
}

func TestDifferentMovieCanPlayBeforeExplicitQueue(t *testing.T) {
	r := newVersionRig(t, 1000)
	a := r.a
	a.Cfg.NoAutoplay = true
	a.T = gfx.NewTextCache(0, nil)
	ep, film := r.item(t, "ep1"), r.item(t, "film")
	a.enqueueItem(ep, false)
	a.enqueueItem(ep, false)
	q := a.sessionQueue()
	press := func(k input.Key) { a.key(input.Event{Key: k}, time.Now()) }
	a.Push(NewPreplay(a, film))
	press(input.Enter)
	if ch := r.chooser(t); ch.items[ch.cur] != "Play now and keep queue" {
		t.Fatal("playing a different film did not default to keeping the queue")
	}
	press(input.Back)
	press(input.Enter)
	a.Player.Access = func() error { return errors.New("playback is locked") }
	press(input.Enter)
	if a.Notice != "playback is locked" {
		t.Fatal("did not reach the playback access check")
	}
	if !slices.Equal(q.items, []*jellyfin.Item{ep, ep}) || q.started || len(r.playedSources()) > 0 {
		t.Fatal("cancelling the queue choice or playback gate modified the queue")
	}
	a.Player.Access = nil
	press(input.Enter)
	press(input.Enter)
	if ch := r.chooser(t); ch.title != "Play which version?" {
		t.Fatalf("unexpected edition chooser %q", ch.title)
	}
	press(input.Enter)
	if !sameSources(r.playedSources(), "film-12", "ep1-12", "ep1-12") || len(q.items) != 0 {
		t.Fatalf("Play now did not return to each queued occurrence: %v", r.playedSources())
	}
}

func TestSeasonDetailKeepsSavedPlaylistAndItsResumePoint(t *testing.T) {
	r := newVersionRig(t, 950)
	a := r.a
	ep, film := r.item(t, "ep1"), r.item(t, "film")
	a.playSavedPlaylist("saved", []*jellyfin.Item{ep, film, ep, film}, 2, false)
	r.pick(t, 2)
	s := &Season{app: a, eps: []*jellyfin.Item{r.item(t, "ep1"), r.item(t, "ep2")}, seasons: []*jellyfin.Item{{ID: "season"}}}
	s.rebuild()
	a.Push(s)
	if s.actions[0] != "Resume 15:50" {
		t.Fatalf("stale Jellyfin metadata hid the stopped occurrence: %v", s.actions)
	}
	a.key(input.Event{Key: input.Enter}, time.Now())
	q := a.sessionQueue()
	if len(q.items) != 4 || q.index != 2 || q.origin.playlistKey != "saved" || q.items[3] != film ||
		!sameSources(r.playedSources(), "ep1-13", "ep1-13") || !strings.Contains(r.logs.String(), "play Title ep1 (ep1) at 950") {
		t.Fatalf("playing the episode from its season lost the saved lineup or its occurrence: %v", r.playedSources())
	}
}

func TestPlayNowInStoppedPlaylistPreservesUpcomingOccurrences(t *testing.T) {
	r := newVersionRig(t, 300)
	a := r.a
	a.T = gfx.NewTextCache(0, nil)
	ep, later := r.item(t, "ep1"), r.item(t, "film")
	a.playSavedPlaylist("saved", []*jellyfin.Item{ep, later, later}, 0, false)
	r.pick(t, 2)
	// The movie's detail has a fresh Item. Promote the first of its two
	// saved occurrences, leaving the second where the viewer put it.
	now := r.item(t, "film")
	playNow := func(it *jellyfin.Item, version int) {
		a.Push(NewPreplay(a, it))
		a.key(input.Event{Key: input.Enter}, time.Now())
		pickQueueAction(t, a, "Play now and keep queue")
		r.pick(t, version)
	}
	r.stopAt(600)
	playNow(now, 2)
	q := a.sessionQueue()
	if !slices.Equal(q.items, []*jellyfin.Item{now, ep, later}) || q.index != 0 || !q.manuallyAdded(0) ||
		q.origin.playlistKey != "saved" || !sameSources(r.playedSources(), "ep1-13", "film-13") {
		t.Fatal("Play now did not move just the first matching occurrence ahead of the interrupted episode")
	}
	third := r.item(t, "film2")
	r.stopAt(800)
	playNow(third, 1)
	if !slices.Equal(q.items, []*jellyfin.Item{third, now, ep, later}) || q.index != 0 {
		t.Fatal("a second interruption lost the return order")
	}
	for _, it := range []*jellyfin.Item{now, ep} {
		a.useVersion(it, it.ID+"-12")
		a.noteVersion(it, it.VersionID)
		it.ViewOffset = 0
	}
	r.stopAt(1000)
	a.playSessionQueue(q.index)
	if !sameSources(r.playedSources(), "ep1-13", "film-13", "film2-12", "film2-12", "film-13", "ep1-13", "film-12") || len(q.items) != 0 {
		t.Fatalf("nested interruptions lost an edition or replayed a promoted title: %v", r.playedSources())
	}
	for _, start := range []string{"Title film2 (film2) at 800", "Title film (film) at 600", "Title ep1 (ep1) at 300"} {
		if !strings.Contains(r.logs.String(), "play "+start) {
			t.Fatalf("missing resumed occurrence %q:\n%s", start, r.logs.String())
		}
	}
}

func TestReplacingSavedPlaylistNeedsConfirmedPlayback(t *testing.T) {
	r := newVersionRig(t, 300)
	a := r.a
	ep, film := r.item(t, "ep1"), r.item(t, "film")
	a.playSavedPlaylist("first", []*jellyfin.Item{ep, film}, 0, false)
	r.pick(t, 1)
	try := func() { a.playSavedPlaylist("second", []*jellyfin.Item{film, ep}, 0, false) }
	try()
	pickQueueAction(t, a, "Keep current queue")
	try()
	pickQueueAction(t, a, "Replace queue and play")
	a.key(input.Event{Key: input.Back}, time.Now())
	q := a.sessionQueue()
	if q.origin.playlistKey != "first" || q.items[0] != ep || !sameSources(r.playedSources(), "ep1-12") {
		t.Fatal("cancelled replacement modified the saved lineup")
	}
	try()
	pickQueueAction(t, a, "Replace queue and play")
	r.pick(t, 1)
	if q.origin.playlistKey != "second" || !slices.Equal(q.items, []*jellyfin.Item{film, ep}) {
		t.Fatal("confirmed replacement did not start the new playlist")
	}
}

func TestPromotedSeasonEpisodeReturnsBeforeAutomaticTail(t *testing.T) {
	r := newVersionRig(t, 1000)
	a := r.a
	a.Cfg.NoAutoplay = true
	first, second, film := r.item(t, "ep1"), r.item(t, "ep2"), r.item(t, "film")
	q := a.sessionQueue()
	q.reset([]*jellyfin.Item{first, second, second}, 0, queueMode{})
	q.offset, q.versionID = 450, "ep1-13"
	a.enqueueItem(film, false)
	try := func() {
		a.PlayQueue(second, 0, []*jellyfin.Item{first, second}, 1, nil)
		pickQueueAction(t, a, "Play now and keep queue")
	}
	try()
	a.key(input.Event{Key: input.Back}, time.Now())
	if !slices.Equal(q.items, []*jellyfin.Item{first, film, second, second}) || !q.started || q.offset != 450 {
		t.Fatal("cancelling the edition picker disrupted the original interrupted episode")
	}
	try()
	r.pick(t, 1)
	if !sameSources(r.playedSources(), "ep2-12", "ep1-13", "film-12") || !strings.Contains(r.logs.String(), "play Title ep1 (ep1) at 450") {
		t.Fatalf("promoted episode did not return to the interrupted episode and the explicit pick: %v", r.playedSources())
	}
	if !slices.Equal(q.items, []*jellyfin.Item{second, first, film, second}) || q.index != 3 || q.started {
		t.Fatal("the remaining automatic episode did not honor disabled autoplay")
	}
}

func TestPlaylistShuffleKeepsOrderAndDuplicateOccurrences(t *testing.T) {
	r := newVersionRig(t, 1000)
	r.a.Cfg.NoAutoplay = true
	film, episode := r.item(t, "film"), r.item(t, "ep1")
	items := []*jellyfin.Item{film, episode, film, r.item(t, "ep2")}
	saved := slices.Clone(items)
	r.a.PlayPlaylist(items, 0, true)
	if !slices.Equal(items, saved) {
		t.Fatal("shuffle changed the saved order")
	}
	parts := r.playedSources()
	slices.Sort(parts)
	if !sameSources(parts, "ep1-12", "ep2-12", "film-12", "film-12") {
		t.Fatalf("shuffle played %v, want every saved occurrence", parts)
	}
}

func TestPlaylistInterruptionsStopTheLineup(t *testing.T) {
	for _, tc := range []struct {
		name, worker string
		back, notice bool
		wantOffset   int
	}{
		{"worker error", "exit 1", false, true, 0},
		{"status error", `printf 'state=error\nerror=Unavailable\n' > "$1"`, false, true, 0},
		{"Back during startup", "sleep 0.2", true, false, 0},
		// jfplay exits zero and writes "ended" for a FIFO stop or SIGTERM.
		{"external stop halfway", `printf 'state=ended\nposition=500\nduration=1000\n' > "$1"`, false, false, 500},
		{"external stop at the end", `printf 'state=ended\nnatural_end=0\nposition=999.99\nduration=1000\n' > "$1"`, false, false, 999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newResumeRig(t, 1000, 0, 0)
			r.free()
			r.a.Player.exec = func(string, ...string) *exec.Cmd {
				return exec.Command("sh", "-c", tc.worker, "worker", r.a.Player.Status)
			}
			if tc.back {
				keys := make(chan input.Event, 1)
				keys <- input.Event{Key: input.Back}
				r.a.events = keys
			}
			first, second := filmCopy(), filmCopy()
			second.Title = "Second"
			r.a.PlayPlaylist([]*jellyfin.Item{first, second}, 0, false)
			if strings.Contains(r.logs.String(), "play Second (") {
				t.Fatalf("advanced after %s", tc.name)
			}
			if tc.notice && r.a.Notice == "" {
				t.Fatalf("%s was not shown", tc.name)
			}
			q := r.a.sessionQueue()
			if len(q.items) != 2 || q.index != 0 || !q.started || q.offset != tc.wantOffset {
				t.Fatalf("queue lost its place after %s: index %d, offset %d, size %d", tc.name, q.index, q.offset, len(q.items))
			}
		})
	}
}

func TestQueueFailedStartKeepsStoppedLineup(t *testing.T) {
	for _, action := range []string{"Play from here", "Replace queue", "Play now and keep queue", "Back during startup"} {
		t.Run(action, func(t *testing.T) {
			r := newVersionRig(t, 375)
			a := r.a
			a.T = gfx.NewTextCache(0, nil)
			film, other := r.item(t, "film"), r.item(t, "film2")
			a.playSavedPlaylist("saved", []*jellyfin.Item{film, other}, 0, false)
			r.pick(t, 1)
			logPath := a.Player.LogTo
			worker := `printf 'state=error\nerror=Unavailable\n' > "$1"; exit 1`
			if action == "Replace queue" {
				a.Player.LogTo = t.TempDir() // synchronous start failure
			}
			if action == "Back during startup" {
				worker = "sleep 0.2"
			}
			a.Player.exec = func(string, ...string) *exec.Cmd {
				return exec.Command("sh", "-c", worker, "worker", a.Player.Status)
			}
			if action == "Play from here" || action == "Back during startup" {
				a.openQueue()
				a.key(input.Event{Key: input.Down}, time.Now())
				a.key(input.Event{Key: input.Enter}, time.Now())
				pickQueueAction(t, a, "Play from here")
			} else {
				a.PlayAt(other, 0)
				pickQueueAction(t, a, action)
			}
			if action == "Back during startup" {
				keys := make(chan input.Event, 1)
				keys <- input.Event{Key: input.Back}
				a.events = keys
			}
			r.pick(t, 2)
			a.events = nil
			if action != "Back during startup" && a.Notice == "" {
				t.Fatal("missing startup error")
			}
			q := a.sessionQueue()
			if q.origin.playlistKey != "saved" || !slices.Equal(q.items, []*jellyfin.Item{film, other}) ||
				q.index != 0 || q.firstEditable() != 1 || q.startOffset(0) != 375 {
				t.Fatalf("failed start displaced the saved lineup: %+v", q)
			}
			a.Player.LogTo = logPath
			r.stopAt(400)
			a.playSessionQueue(0)
			// the rig counts a start at its PlaybackInfo, so the other film's
			// failed start is listed too: only the original film's matter
			film1 := slices.DeleteFunc(r.playedSources(), func(s string) bool { return strings.HasPrefix(s, "film2") })
			if !sameSources(film1, "film-12", "film-12") || !strings.Contains(r.logs.String(), "play Title film (film) at 375") {
				t.Fatalf("retry did not resume the original film at 6:15: %v\n%s", r.playedSources(), r.logs.String())
			}
		})
	}
}

func TestQueueFailedAutoplayLeavesNextEditable(t *testing.T) {
	r := newVersionRig(t, 1000)
	a := r.a
	play := a.Player.exec
	a.Player.exec = func(name string, args ...string) *exec.Cmd {
		if strings.HasPrefix(r.lastSource(), "film2") {
			return exec.Command("sh", "-c", "exit 1")
		}
		return play(name, args...)
	}
	first, next := r.item(t, "film"), r.item(t, "film2")
	a.PlayPlaylist([]*jellyfin.Item{first, next}, 0, false)
	r.pick(t, 1)
	q := a.sessionQueue()
	if a.Notice == "" || q.index != 1 || q.started || !q.remove(1) || len(q.items) != 0 {
		t.Fatal("a failed automatic start should leave the unplayed film ready for retry or removal")
	}
}

func TestQueueDetailVersionOverridesOnlyMatchingStop(t *testing.T) {
	r := newVersionRig(t, 375)
	a := r.a
	a.T = gfx.NewTextCache(0, nil)
	film := r.item(t, "film")
	a.PlayPlaylist([]*jellyfin.Item{film, film}, 0, false)
	r.pick(t, 1)
	q := a.sessionQueue()
	q.entries[1].interrupted = &queueStop{offset: 120, versionID: "film-12"}
	p := NewPreplay(a, r.item(t, "film"))
	a.Push(p)
	p.cur = slices.IndexFunc(p.actions, func(action string) bool { return strings.HasPrefix(action, "Version") })
	a.key(input.Event{Key: input.Enter}, time.Now())
	r.pick(t, 2)
	p.cur = 0
	a.key(input.Event{Key: input.Enter}, time.Now())
	if !sameSources(r.playedSources(), "film-12", "film-13") || !strings.Contains(r.logs.String(), "play Title film (film) at 375") ||
		q.stopAt(1).versionID != "film-12" || q.startOffset(1) != 120 {
		t.Fatalf("explicit version choice did not apply only to the current bookmark: %v", r.playedSources())
	}
}

func TestPlaylistWorkerCompletionWithUnknownDuration(t *testing.T) {
	s := &Session{}
	for _, tc := range []struct {
		end  string
		want bool
	}{
		{"1", true},  // drained
		{"0", false}, // stopped at the same timestamp
	} {
		status := map[string]string{"state": "ended", "position": "3.5", "duration": "0", "natural_end": tc.end}
		if got := s.playlistReachedEnd(status); got != tc.want {
			t.Errorf("natural_end=%s: playlistReachedEnd = %t, want %t", tc.end, got, tc.want)
		}
	}
}

// A server can close a transcode cleanly long before the title's end. The
// worker drains what it was sent and reports a natural end all the same.
func TestPlaylistWorkerCompletionNeedsTheTail(t *testing.T) {
	for _, tc := range []struct {
		name             string
		duration         float64
		position, worker string
		direct, want     bool
	}{
		{"stream closed early", 1300, "69.2", "1300", false, false},
		{"closed early after a resume", 1300, "700", "1900", false, false},
		{"ran into the tail", 1300, "1288.4", "1300", false, true},
		{"direct file a little short of the item", 1300, "1279.9", "1280", true, true},
		{"clip shorter than the tail", 20, "19.9", "20", true, true},
		{"missing position", 1300, "", "1300", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Session{direct: tc.direct, item: &jellyfin.Item{Duration: int(tc.duration)}}
			status := map[string]string{"state": "ended", "natural_end": "1", "position": tc.position, "duration": tc.worker}
			if got := s.playlistReachedEnd(status); got != tc.want {
				t.Errorf("playlistReachedEnd = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestPlaylistTerminalPosition(t *testing.T) {
	for _, tc := range []struct {
		name             string
		duration         float64
		position, worker string
		direct, want     bool
	}{
		{"short clip stopped", 5, "0.1", "5", true, false},
		{"short clip drained", 5, "4.975", "5", true, true},
		{"transcode restarted at offset", 1000, "999.8", "1450", false, true},
		{"direct version has its own duration", 1050, "999.8", "1000", true, true},
		{"missing duration", 0, "10", "0", false, false},
		{"missing position", 1000, "", "1000", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Session{direct: tc.direct, item: &jellyfin.Item{Duration: int(tc.duration)}}
			status := map[string]string{"position": tc.position, "duration": tc.worker}
			if got := s.playlistReachedEnd(status); got != tc.want {
				t.Errorf("playlistReachedEnd = %t, want %t", got, tc.want)
			}
		})
	}
}
