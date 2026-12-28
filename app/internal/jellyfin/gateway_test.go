package jellyfin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func gatewayFor(t *testing.T, c *Client) *Gateway {
	t.Helper()
	g, err := c.NewGateway(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	return g
}

func TestGatewayPrebuffer(t *testing.T) {
	for _, path := range []string{"/movie.mp4", "/main.m3u8"} {
		t.Run(path, func(t *testing.T) {
			var hits atomic.Int32
			media := strings.Repeat("0123456789", 70000)
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if !strings.Contains(r.Header.Get("Authorization"), `Token="test-token"`) {
					t.Error("missing media credential")
				}
				if r.URL.Path == "/main.m3u8" {
					io.WriteString(w, "#EXTM3U\n#EXTINF:1,\nsegment.ts\n#EXT-X-ENDLIST\n")
					return
				}
				http.ServeContent(w, r, r.URL.Path, time.Time{}, strings.NewReader(media))
			}))
			defer s.Close()
			store := &MemoryStore{}
			store.SetCredentials(Credentials{Token: "test-token"})
			c := New(s.URL, "", "device", store)
			c.SetHTTPClient(s.Client())
			g := gatewayFor(t, c)
			g.Prebuffer(t.Context(), s.URL+path)
			before := hits.Load()
			if before == 0 || path == "/main.m3u8" && before != 2 {
				t.Fatalf("prebuffer made %d requests", before)
			}
			fetch := func(raw, rng string) string {
				t.Helper()
				req, err := http.NewRequest(http.MethodGet, raw, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Range", rng)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			local, err := g.URL(s.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			if path == "/main.m3u8" {
				list := fetch(local, "bytes=0-")
				local, err = g.URL(s.URL + "/segment.ts")
				if err != nil || !strings.Contains(list, local) {
					t.Fatal("the playlist did not use the checked segment URL")
				}
			}
			if got := fetch(local, "bytes=0-"); got != media || hits.Load() != before {
				t.Fatalf("opening read %d bytes with %d upstream requests", len(got), hits.Load())
			}
			if got := fetch(local, "bytes=2-5"); got != "2345" || hits.Load() != before+1 {
				t.Fatalf("seek returned %q with %d upstream requests", got, hits.Load())
			}
		})
	}
}

func TestGatewayPrebufferRecoversInterruptedMedia(t *testing.T) {
	const size = 1 << 20
	const sent = (512 << 10) + 123
	media := strings.Repeat("0123456789abcdef", size/16)
	for _, tc := range []struct {
		name          string
		partial       bool
		invalidResume bool
	}{
		{name: "full response"},
		{name: "partial response", partial: true},
		{name: "wrong offset", invalidResume: true},
		{name: "range ignored", invalidResume: true},
		{name: "changed media", invalidResume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"movie"`)
				if requests.Add(1) == 1 {
					w.Header().Set("Content-Length", fmt.Sprint(size))
					if tc.partial {
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", size-1, size))
						w.WriteHeader(http.StatusPartialContent)
					}
					io.WriteString(w, media[:sent])
					return
				}
				if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=%d-%d", sent, size-1) {
					t.Errorf("resume range %q", got)
				}
				if r.Header.Get("If-Range") != `"movie"` {
					t.Error("missing original validator")
				}
				switch tc.name {
				case "wrong offset":
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", sent-1, size-2, size))
					w.WriteHeader(http.StatusPartialContent)
					io.WriteString(w, media[sent-1:size-1])
					return
				case "range ignored":
					io.WriteString(w, media)
					return
				case "changed media":
					w.Header().Set("ETag", `"replacement"`)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", sent, size-1, size))
					w.Header().Set("Content-Length", fmt.Sprint(size-sent))
					w.WriteHeader(http.StatusPartialContent)
					io.WriteString(w, media[sent:])
					return
				}
				http.ServeContent(w, r, "movie.mp4", time.Time{}, strings.NewReader(media))
			}))
			defer server.Close()
			client := New(server.URL, "", "device", &MemoryStore{})
			client.SetHTTPClient(server.Client())
			g := gatewayFor(t, client)
			g.Prebuffer(t.Context(), server.URL+"/movie.mp4")
			local, err := g.URL(server.URL + "/movie.mp4")
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=0-")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if requests.Load() != 2 {
				t.Fatalf("made %d requests, want exactly one retry", requests.Load())
			}
			if tc.invalidResume {
				if err == nil || string(data) != media[:sent] {
					t.Fatalf("invalid range was appended: %d bytes, %v", len(data), err)
				}
				return
			}
			if err != nil || string(data) != media {
				t.Fatalf("resumed read returned %d bytes, %v", len(data), err)
			}
		})
	}
}

func TestGatewayPrebufferTruncatedChunkedMedia(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // start a chunked response without a Content-Length
		io.WriteString(w, strings.Repeat("x", 512<<10))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // disconnect before the terminating chunk
	}))
	defer server.Close()
	client := New(server.URL, "", "device", &MemoryStore{})
	client.SetHTTPClient(server.Client())
	g := gatewayFor(t, client)
	g.Prebuffer(t.Context(), server.URL+"/movie")
	local, err := g.URL(server.URL + "/movie")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if n != 512<<10 || err != io.ErrUnexpectedEOF {
		t.Fatalf("read %d bytes, error %v, want a truncated stream", n, err)
	}
	if count, failure := g.Trailing(); count != 1 || failure.Playlist || failure.BeforeMedia {
		t.Fatalf("trailing failures: %d, last: %+v", count, failure)
	}
}

func TestGatewayPrebufferReleasesUpstream(t *testing.T) {
	for _, rng := range []string{"bytes=0-", "bytes=2-5", ""} {
		t.Run("range="+rng, func(t *testing.T) {
			released := make(chan struct{})
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=0-" {
					w.WriteHeader(http.StatusOK)
					io.WriteString(w, "fresh response")
					return
				}
				w.Header().Set("Content-Range", "bytes 0-1048575/1048576")
				w.WriteHeader(http.StatusPartialContent)
				io.WriteString(w, strings.Repeat("x", 512<<10))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(released)
			}))
			defer server.Close()
			c := New(server.URL, "", "device", &MemoryStore{})
			c.SetHTTPClient(server.Client())
			g := gatewayFor(t, c)
			defer g.Close()
			g.Prebuffer(t.Context(), server.URL+"/movie")
			local, err := g.URL(server.URL + "/movie")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, local, nil)
			if err != nil {
				t.Fatal(err)
			}
			if rng != "" {
				req.Header.Set("Range", rng)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if rng == "bytes=0-" {
				if resp.StatusCode != http.StatusPartialContent {
					t.Fatalf("opening status %d", resp.StatusCode)
				}
				cancel() // disconnect while the upstream is stalled
			} else if resp.StatusCode != http.StatusOK {
				t.Fatalf("unexpected cached partial response for %q", rng)
			}
			select {
			case <-released:
			case <-time.After(2 * time.Second):
				t.Fatal("prebuffered request survived the worker disconnect or seek")
			}
		})
	}
}

func TestGatewayTLSRangeAndCredentials(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !strings.Contains(r.Header.Get("Authorization"), `Token="test-token"`) {
			t.Error("missing upstream token")
		}
		if strings.Contains(r.URL.RawQuery, "token") {
			t.Error("query credential sent")
		}
		if r.Header.Get("Range") != "bytes=2-5" {
			t.Error("range lost")
		}
		w.Header().Set("Content-Range", "bytes 2-5/10")
		w.Header().Set("Content-Length", "4")
		w.Header().Set("Set-Cookie", "private=secret")
		w.WriteHeader(206)
		io.WriteString(w, "2345")
	}))
	defer s.Close()
	store := &MemoryStore{}
	store.SetCredentials(Credentials{Token: "test-token"})
	c := New(s.URL, "", "device", store)
	g := gatewayFor(t, c)
	local, err := g.URL(s.URL + "/video?api_key=test-token")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(local, "test-token") {
		t.Fatal("token in worker URL")
	}
	request, _ := http.NewRequest("GET", local, nil)
	request.Header.Set("Range", "bytes=2-5")
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 502 || hits.Load() != 0 {
		t.Fatal("gateway accepted untrusted certificate")
	}
	g.Close()
	c.SetHTTPClient(s.Client())
	g = gatewayFor(t, c)
	local, _ = g.URL(s.URL + "/video?ApiKey=test-token")
	request, _ = http.NewRequest("GET", local, nil)
	request.Header.Set("Range", "bytes=2-5")
	resp, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || string(data) != "2345" || resp.Header.Get("Content-Range") != "bytes 2-5/10" {
		t.Fatalf("range response: %d %q", resp.StatusCode, data)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Fatal("cookie forwarded to worker")
	}
	g.Close()
	if r, e := http.Get(local); e == nil {
		r.Body.Close()
		t.Fatal("closed gateway still accepts requests")
	}
}

func TestGatewayPlaylistAndRedirectBoundaries(t *testing.T) {
	var leaked atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer sink.Close()
	var upstream string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, sink.URL+"/stolen", 307)
		case "/bad.m3u8":
			io.WriteString(w, "#EXTM3U\n"+sink.URL+"/segment.ts\n")
		case "/good.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\""+upstream+"/key?api_key=old-token\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1,\n/segment.ts\n")
		default:
			io.WriteString(w, "media bytes")
		}
	}))
	defer s.Close()
	upstream = s.URL
	c := New(s.URL, "", "device", nil)
	c.AllowLocalHTTP(true)
	g := gatewayFor(t, c)
	for _, path := range []string{"/redirect", "/bad.m3u8"} {
		local, _ := g.URL(s.URL + path)
		resp, err := http.Get(local)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 502 {
			t.Errorf("unsafe request accepted: %s", path)
		}
	}
	local, _ := g.URL(s.URL + "/good.m3u8")
	resp, err := http.Get(local)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(data)
	if resp.StatusCode != 200 || strings.Contains(body, "old-token") || strings.Contains(body, upstream+"/") {
		t.Fatalf("playlist: %d %s", resp.StatusCode, body)
	}
	for _, suffix := range []string{"/key", "/init.mp4", "/segment.ts"} {
		if !strings.Contains(body, g.origin+g.prefix+suffix) {
			t.Errorf("missing rewritten %s", suffix)
		}
	}
	base, _ := url.Parse(s.URL + "/main.m3u8")
	for _, ref := range []string{sink.URL + "/key", "file:///etc/passwd", "crypto:" + s.URL + "/key", "//evil.example.test/key", "http://user@" + strings.TrimPrefix(s.URL, "http://") + "/key"} {
		if _, err := g.playlist([]byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\""+ref+"\"\n"), base); err == nil {
			t.Errorf("unsafe key accepted: %s", ref)
		}
	}
	if leaked.Load() != 0 {
		t.Fatal("foreign server contacted")
	}
	resp, err = http.Get(g.origin + "/no-session/video")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatal("gateway accessible without session capability")
	}
}

func TestGatewayPreservesProxyPathAndCancelsDownloads(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/jellyfin/video%2Fpart" {
			t.Errorf("escaped reverse-proxy path changed: %s", r.URL.EscapedPath())
		}
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer s.Close()
	c := New(s.URL+"/jellyfin", "", "device", nil)
	c.AllowLocalHTTP(true)
	g := gatewayFor(t, c)
	u, err := g.URL(s.URL + "/jellyfin/video%2Fpart")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.Get(u); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	g.Close()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("gateway left upstream download running")
	}
	<-done
}

func TestGatewayReportsFailuresWithoutAddresses(t *testing.T) {
	other := httptest.NewServer(http.NotFoundHandler())
	foreign := other.URL
	other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/main.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXTINF:1,\nsegment0.ts\n")
		case "/foreign.m3u8":
			io.WriteString(w, "#EXTM3U\n"+foreign+"/segment.ts\n")
		case "/gone.m3u8":
			w.WriteHeader(404)
		case "/good.ts":
			io.WriteString(w, "media bytes")
		default:
			w.WriteHeader(500)
		}
	}))
	defer s.Close()
	c := New(s.URL, "", "device", nil)
	c.AllowLocalHTTP(true)
	g := gatewayFor(t, c)
	var mu sync.Mutex
	var got []GatewayFailure
	g.OnFailure(func(f GatewayFailure) {
		mu.Lock()
		got = append(got, f)
		mu.Unlock()
	})
	for _, step := range []struct {
		path   string
		status int
	}{{"/main.m3u8", 200}, {"/segment0.ts", 502}, {"/gone.m3u8", 502}, {"/foreign.m3u8", 502}, {"/good.ts", 200}, {"/segment1.ts", 502}} {
		local, err := g.URL(s.URL + step.path)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(local)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != step.status {
			t.Fatalf("%s: status %d, want %d", step.path, resp.StatusCode, step.status)
		}
	}
	// the server stops answering: a connection failure, not a refusal
	local, _ := g.URL(s.URL + "/segment2.ts")
	s.Close()
	if resp, err := http.Get(local); err == nil {
		resp.Body.Close()
	}
	want := []GatewayFailure{
		{false, 500, "the server answered HTTP 500", true},
		{true, 404, "the server answered HTTP 404", true},
		{true, 0, "the server's playlist names an address the app does not allow", true},
		{false, 500, "the server answered HTTP 500", false},
		{false, 0, "the server refused the connection", false},
	}
	// playlist failures and those before the last delivered media do not count
	if n, last := g.Trailing(); n != 2 || last != want[4] {
		t.Errorf("trailing failures: %d, newest %+v", n, last)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("failures: %+v", got)
	}
	for i, f := range got {
		if f != want[i] {
			t.Errorf("failure %d: %+v, want %+v", i, f, want[i])
		}
		if f.Refused() != (want[i].Status != 0) {
			t.Errorf("failure %d: Refused() = %v", i, f.Refused())
		}
		if line := f.String(); strings.Contains(line, "127.0.0.1") || strings.Contains(line, "segment") {
			t.Errorf("failure %d names an address or a path: %s", i, line)
		}
	}
	if line := got[0].String(); line != "media request failed before any media was delivered: the server answered HTTP 500" {
		t.Errorf("log line: %s", line)
	}
}
