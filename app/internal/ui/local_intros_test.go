package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"plexcrt/internal/gfx"
	"plexcrt/internal/input"
	"plexcrt/internal/jellyfin"
)

func TestLocalIntrosKeepsTheExistingSettingAndUsesSkip(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"pre_rolls":true}`), &cfg); err != nil || !cfg.PlayLocalIntros {
		t.Fatalf("existing Local Intros setting was lost: %v", err)
	}
	if got := (&Playing{localIntro: localIntroPlaying}).skipLabel(); got != "Skip" {
		t.Fatalf("local intro button = %q, want Skip", got)
	}
}

func TestDiscardPreparedTitleRestoresSubtitleTrial(t *testing.T) {
	g := newBurnGuard(t, "3", func() bool { return true }, nil)
	g.app.undrawable("film", "3")
	item, err := g.player.Client.Item(t.Context(), "film")
	if err != nil {
		t.Fatal(err)
	}
	trial := make(chan bool, 2)
	g.player.LoseSubtitle = func(itemID, id string, lost bool) {
		g.app.loseSubtitle(itemID, id, lost)
		trial <- lost
	}
	title := g.player.prepareTitle(item, nil)
	select {
	case lost := <-trial:
		if !lost {
			t.Fatal("expected the refused burn-in to start a trial")
		}
	case <-time.After(3 * time.Second):
		title.discard()
		t.Fatal("no subtitle trial during preparation")
	}
	title.discard()
	select {
	case lost := <-trial:
		if lost || g.app.subtitleLost("film", "3") {
			t.Fatal("canceled preparation left the subtitle marked lost")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled preparation did not close the subtitle trial")
	}
}

// Only signal a frame after the fake worker has started the clip. Otherwise
// preparation can race the clip's own PlaybackInfo request in the fixture.
type introPresenter struct {
	*foreignPresenter
	status string
}

func (p *introPresenter) Foreign() bool {
	return readPlayerStatus(p.status)["state"] == "playing"
}

func TestLocalIntrosPlayback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		disabled    bool
		missing     bool
		badClip     bool
		badTitle    bool
		stopped     bool
		lostCore    bool
		prebuffer   bool
		failPrepare bool
		offset      int
		key         input.Key
		want        []string
		wantReports []string
	}{
		{name: "natural end", want: []string{"local intros", "one:0", "two:0", "title:0"}, wantReports: []string{"one", "two", "title"}},
		{name: "prepare during first clip", prebuffer: true, want: []string{"local intros", "one:0", "title:0", "media", "two:0"}, wantReports: []string{"one", "two", "title"}},
		{name: "retry failed preparation at launch", prebuffer: true, failPrepare: true, want: []string{"local intros", "one:0", "title:0", "two:0", "title:0"}, wantReports: []string{"one", "two", "title"}},
		{name: "cancel during preparation", prebuffer: true, key: input.Back, want: []string{"local intros", "one:0", "title:0", "media"}, wantReports: []string{"one", "title"}},
		{name: "skip during stalled prebuffer", prebuffer: true, key: input.Enter, want: []string{"local intros", "one:0", "title:0", "media"}, wantReports: []string{"one", "title"}},
		{name: "prepared title exits before first frame", prebuffer: true, badTitle: true, want: []string{"local intros", "one:0", "title:0", "media", "two:0"}, wantReports: []string{"one", "two", "title"}},
		{name: "skip while loading", key: input.Enter, want: []string{"local intros", "one:0", "title:0"}, wantReports: []string{"title"}},
		{name: "back while loading", key: input.Back, want: []string{"local intros", "one:0"}},
		{name: "endpoint absent", missing: true, want: []string{"local intros", "title:0"}, wantReports: []string{"title"}},
		{name: "unplayable clip", badClip: true, want: []string{"local intros", "one:0", "title:0"}, wantReports: []string{"title"}},
		{name: "external stop", stopped: true, want: []string{"local intros", "one:0"}, wantReports: []string{"one"}},
		{name: "core replaced during clip", lostCore: true, want: []string{"local intros", "one:0"}, wantReports: []string{"one"}},
		{name: "resume", offset: 30, want: []string{"title:30"}, wantReports: []string{"title"}},
		{name: "disabled", disabled: true, want: []string{"title:0"}, wantReports: []string{"title"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PLEXCRT_NOPLAY", "")
			keys := make(chan input.Event, 1)
			workers := make(chan string, 3)
			var mu sync.Mutex
			var failedPreparation atomic.Bool
			var requests, reports []string
			dir := t.TempDir()
			ready := filepath.Join(dir, "ready")
			record := func(list *[]string, value string) {
				mu.Lock()
				*list = append(*list, value)
				mu.Unlock()
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/Items/title/Intros":
					record(&requests, "local intros")
					if tc.missing {
						http.NotFound(w, r)
						return
					}
					io.WriteString(w, `{"Items":[{"Id":"one","Type":"Video","RunTimeTicks":40000000},{"Id":"two","Type":"Video","RunTimeTicks":40000000}]}`)
				case r.URL.Path == "/stream.m3u8":
					io.WriteString(w, "#EXTM3U\n#EXTINF:1,\nfirst.ts\n#EXT-X-ENDLIST\n")
				case r.URL.Path == "/first.ts":
					record(&requests, "media")
					if tc.key != 0 {
						io.WriteString(w, "partial segment")
						w.(http.Flusher).Flush()
						keys <- input.Event{Key: tc.key}
						<-r.Context().Done()
						return
					}
					io.WriteString(w, "first segment")
					if err := os.WriteFile(ready, nil, 0600); err != nil {
						t.Error(err)
					}
				case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
					id := strings.Split(r.URL.Path, "/")[2]
					var body struct{ StartTimeTicks int64 }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					record(&requests, fmt.Sprintf("%s:%d", id, jellyfin.Seconds(body.StartTimeTicks)))
					if tc.failPrepare && id == "title" && failedPreparation.CompareAndSwap(false, true) {
						// Let the first intro finish even though no media was prefetched.
						if err := os.WriteFile(ready, nil, 0600); err != nil {
							t.Error(err)
						}
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					if tc.badClip && id == "one" {
						http.NotFound(w, r)
						return
					}
					if tc.key != 0 && id == "one" && !tc.prebuffer {
						keys <- input.Event{Key: tc.key}
						<-r.Context().Done()
						return
					}
					if !tc.prebuffer || id != "title" {
						workers <- id
					}
					fmt.Fprintf(w, `{"PlaySessionId":%q,"MediaSources":[{"Id":"source","Protocol":"File","TranscodingUrl":"/stream.m3u8","TranscodingProtocol":"hls"}]}`, id)
				case r.URL.Path == "/Sessions/Playing/Stopped":
					var body struct {
						ItemID string
						Failed bool
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					wantFailed := tc.key == input.Back || tc.badTitle
					if body.ItemID == "title" && body.Failed != wantFailed {
						t.Errorf("title stop Failed = %v, want %v", body.Failed, wantFailed)
					}
					record(&reports, body.ItemID)
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer srv.Close()
			store := &jellyfin.MemoryStore{}
			store.SetCredentials(jellyfin.Credentials{UserID: "user", Token: "test-token"})
			client := testJellyfinClient(srv.URL, "", "device", store)
			client.SetHTTPClient(srv.Client())
			p := &Player{Client: client, Binary: "jfplay-local-intros-test", Fifo: filepath.Join(dir, "fifo"),
				Status: filepath.Join(dir, "status"), LogTo: filepath.Join(dir, "log"), DirectPlay: func() bool { return false }}
			p.exec = func(string, ...string) *exec.Cmd {
				id := "title"
				if !tc.prebuffer || len(workers) > 0 {
					id = <-workers
				}
				if tc.prebuffer && id == "one" {
					return exec.Command("sh", "-c", `printf 'state=playing\nposition=1\n' > "$1"
						i=0
						while test "$i" -lt 100; do
							if test -f "$2"; then
								printf 'state=ended\nnatural_end=1\nposition=4\nduration=4\n' > "$1"
								exit 0
							fi
							i=$((i+1))
							sleep 0.02
						done
						exit 1`, "worker", p.Status, ready)
				}
				status := "state=ended\nnatural_end=1\nposition=4\nduration=4\n"
				if id == "title" {
					if tc.badTitle {
						return exec.Command("false")
					}
					status = "state=playing\nposition=33\nduration=1000\n"
				} else if tc.lostCore {
					return exec.Command("sh", "-c", `printf 'state=error\nnatural_end=0\nerror=H.264 core was replaced\n' > "$1"
						exit 3`, "worker", p.Status)
				} else if tc.stopped {
					status = "state=ended\nnatural_end=0\nposition=1\nduration=4\n"
				}
				return exec.Command("sh", "-c", `printf '%s' "$1" > "$2"`, "worker", status, p.Status)
			}
			a := &App{Log: log.New(io.Discard, "", 0), Out: &introPresenter{&foreignPresenter{gfx.NewCanvas(8, 4)}, p.Status},
				Player: p, Client: client, Cfg: &Config{PlayLocalIntros: !tc.disabled, NoTheme: true, NoSkipButtons: tc.key == input.Back},
				events: keys, stack: []Screen{&outageTestScreen{}}, Wake: make(chan struct{}, 1), later: make(chan func(), 32)}
			title := filmCopy()
			title.ID = "title"
			start := time.Now()
			a.PlayAt(title, tc.offset)
			settleServerRequest(t, a)
			if tc.prebuffer && tc.key == input.Enter && time.Since(start) > 3*time.Second {
				t.Fatal("Skip waited for the stalled prebuffer")
			}
			if a.playReports == nil {
				t.Fatal("missing playback report completion channel")
			}
			select {
			case <-a.playReports:
			case <-time.After(3 * time.Second):
				t.Fatal("playback did not send its stopped report")
			}
			if tc.prebuffer && tc.key == input.Back {
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					mu.Lock()
					seen := len(reports) == len(tc.wantReports)
					mu.Unlock()
					if seen {
						break
					}
					time.Sleep(time.Millisecond)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(requests, tc.want) || !slices.Equal(reports, tc.wantReports) {
				if output, err := os.ReadFile(p.LogTo + ".failed"); err == nil {
					t.Logf("worker failure: %s", output)
				}
				t.Fatalf("requests %v, stopped reports %v; want %v, %v", requests, reports, tc.want, tc.wantReports)
			}
			if tc.key == input.Back && (title.ViewOffset != 702 || len(a.sessionQueue().items) != 0) {
				t.Fatalf("cancel changed title resume or queue: offset %d, queue %+v", title.ViewOffset, a.sessionQueue())
			}
		})
	}
}
