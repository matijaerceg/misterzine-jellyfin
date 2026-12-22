package jellyfin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// playlistClient is signed in as the synthetic test user.
func playlistClient(t *testing.T, host string) *Client {
	t.Helper()
	c := testClient(host, t.TempDir(), "dev-1", &MemoryStore{})
	c.Store.SetCredentials(Credentials{UserID: testUser, Token: "TESTTOKEN"})
	c.Retries = 0 // a failure is the answer under test
	return c
}

// The catalogue asks for the user's playlists by name and keeps the video
// ones; the server may cap its pages below the size asked for.
func TestVideoPlaylists(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/Items" || q.Get("includeItemTypes") != "Playlist" || q.Get("recursive") != "true" ||
			q.Get("userId") != testUser || q.Get("sortBy") != "SortName" || q.Get("limit") != "500" ||
			!strings.HasSuffix(r.Header.Get("Authorization"), `Token="TESTTOKEN"`) {
			http.NotFound(w, r)
			return
		}
		switch q.Get("startIndex") {
		case "0":
			io.WriteString(w, `{"Items":[
				{"Id":"pl-11","Type":"Playlist","MediaType":"Video","Name":"Caf\u00e9 Night","ChildCount":17,"RunTimeTicks":25920000000000,"ImageTags":{"Primary":"tag11"}},
				{"Id":"pl-12","Type":"Playlist","MediaType":"Audio","Name":"Road Songs"},
				{"Id":"pl-13","Type":"Playlist","Name":"No media type"}
			],"TotalRecordCount":6}`)
		case "3":
			io.WriteString(w, `{"Items":[
				{"Id":"box-1","Type":"BoxSet","MediaType":"Video","Name":"Not a playlist"},
				{"Id":"pl-14","Type":"Playlist","MediaType":"video","Name":"Recent Shorts"},
				{"Id":"pl-15","Type":"Playlist","MediaType":"Photo","Name":"Holiday"}
			],"TotalRecordCount":6}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	lists, err := playlistClient(t, server.URL).VideoPlaylists(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// music and photo playlists are left out; one that names no kind stays
	if len(lists) != 3 {
		t.Fatalf("listed %d video playlists", len(lists))
	}
	if first := lists[0]; first.Type != "playlist" || first.ID != "pl-11" || first.Title != "Cafe Night" ||
		first.Leaves != 17 || first.Duration != 2592000 || first.Thumb != "pl-11/Primary/tag11" || first.Key != "" || first.Playable() {
		t.Errorf("first playlist: %+v", first)
	}
	if second := lists[1]; second.ID != "pl-13" || second.Title != "No media type" {
		t.Errorf("second playlist: %+v", second)
	}
	if third := lists[2]; third.ID != "pl-14" || third.Title != "Recent Shorts" {
		t.Errorf("third playlist: %+v", third)
	}
}

func TestPlaylistItemsKeepOrderAcrossPages(t *testing.T) {
	// This server sends no total. A music track occupies a row on page one,
	// and the same movie opens the playlist and appears again on page two.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/Playlists/list 42/Items" || q.Get("userId") != testUser ||
			!strings.Contains(q.Get("fields"), "MediaSourceCount") {
			http.NotFound(w, r)
			return
		}
		start, _ := strconv.Atoi(q.Get("startIndex"))
		size, _ := strconv.Atoi(q.Get("limit"))
		if size != 500 || start != 0 && start != size {
			http.Error(w, "wrong page", http.StatusBadRequest)
			return
		}
		if start == 0 {
			io.WriteString(w, `{"Items":[`)
			for i := 0; i < size-1; i++ {
				fmt.Fprintf(w, `{"Id":"film-%d","Type":"Movie","Name":"Film %d","PlaylistItemId":"entry-%d"},`, 1000+i, i, i)
			}
			io.WriteString(w, `{"Id":"track-987","Type":"Audio","Name":"A song"}]}`)
			return
		}
		io.WriteString(w, `{"Items":[
			{"Id":"film-1000","Type":"Movie","Name":"Film 0","PlaylistItemId":"entry-500"},
			{"Id":"trailer-1550","Type":"Trailer","Name":"A trailer"},
			{"Type":"Movie","Name":"No id"},
			{"Id":"ep-1551","Type":"Episode","Name":"Pilot","SeriesName":"Example Show","SeriesId":"show-1","ParentIndexNumber":2,"IndexNumber":5,
			 "RunTimeTicks":13200000000,"UserData":{"PlaybackPositionTicks":6000000000}}
		]}`)
	}))
	defer server.Close()
	items, err := playlistClient(t, server.URL).PlaylistItems(context.Background(), "list 42")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 501 {
		t.Fatalf("%d playable items, want 501", len(items))
	}
	for i, it := range items[:499] {
		if it.ID != "film-"+strconv.Itoa(1000+i) || it.Type != "movie" {
			t.Fatalf("item %d is %s %q", i, it.Type, it.ID)
		}
	}
	if again := items[499]; again.ID != "film-1000" || again == items[0] {
		t.Errorf("lost the second copy of film 0")
	}
	if ep := items[500]; ep.ID != "ep-1551" || ep.Type != "episode" || ep.SeriesTitle != "Example Show" || ep.SeriesID != "show-1" ||
		ep.Season != 2 || ep.Index != 5 || ep.Duration != 1320 || ep.ViewOffset != 600 {
		t.Errorf("last episode: %+v", ep)
	}
}

// With a total, pages shorter than the size asked for are followed until
// the rows reach it; a page with no rows before then fails the listing.
func TestPlaylistItemsFollowTheTotal(t *testing.T) {
	for _, endsEarly := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("startIndex") {
			case "0", "1":
				io.WriteString(w, `{"Items":[{"Id":"film-11","Type":"Movie"}],"TotalRecordCount":3,"StartIndex":0}`)
			case "2":
				if endsEarly {
					io.WriteString(w, `{"Items":[],"TotalRecordCount":3}`)
					return
				}
				io.WriteString(w, `{"Items":[{"Id":"ep-12","Type":"Episode"}],"TotalRecordCount":3}`)
			default:
				http.NotFound(w, r)
			}
		}))
		items, err := playlistClient(t, server.URL).PlaylistItems(context.Background(), "42")
		server.Close()
		if endsEarly {
			if err == nil || items != nil {
				t.Fatalf("a listing that ends before its total must fail without a partial list: items=%v, err=%v", items, err)
			}
		} else if err != nil || len(items) != 3 || items[0].ID != "film-11" || items[1].ID != "film-11" || items[2].ID != "ep-12" {
			t.Fatalf("short pages lost playlist entries: items=%v, err=%v", items, err)
		}
	}
}

func TestPlaylistItemsEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Items":[],"TotalRecordCount":0,"StartIndex":0}`)
	}))
	defer server.Close()
	items, err := playlistClient(t, server.URL).PlaylistItems(context.Background(), "42")
	if err != nil || len(items) != 0 {
		t.Fatalf("empty playlist: items=%v, err=%v", items, err)
	}
}

func TestPlaylistItemsLaterPageFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("startIndex") == "0" {
			io.WriteString(w, `{"Items":[{"Id":"film-101","Type":"Movie"}],"TotalRecordCount":2}`)
			return
		}
		http.Error(w, "session expired", http.StatusUnauthorized)
	}))
	defer server.Close()
	items, err := playlistClient(t, server.URL).PlaylistItems(context.Background(), "42")
	if items != nil || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("partly loaded queue: items=%v, error=%v", items, err)
	}
}

// A server that never ends its listing is refused rather than followed.
func TestPlaylistItemsPageCap(t *testing.T) {
	pages := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		io.WriteString(w, `{"Items":[{"Id":"film-1","Type":"Movie"}],"TotalRecordCount":1000000}`)
	}))
	defer server.Close()
	items, err := playlistClient(t, server.URL).PlaylistItems(context.Background(), "42")
	if items != nil || err == nil || !strings.Contains(err.Error(), "exceeded 100 pages") || pages != 100 {
		t.Fatalf("endless listing: %d pages, items=%d, err=%v", pages, len(items), err)
	}
}

func TestPlaylistItemsCancelsRequest(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	c := playlistClient(t, server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.PlaylistItems(ctx, "42")
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled listing returned %v", err)
	}
}
