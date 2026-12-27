package jellyfin

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// A pending read owns its response until it publishes it under g.mu.
// Once published, either the worker or clearBuffers takes ownership.
type bufferedResponse struct {
	cancel   context.CancelFunc
	response *http.Response
	reader   *bufio.Reader
	playlist bool
}

func (g *Gateway) clearBuffers() {
	g.mu.Lock()
	g.bufferDone = true
	buffered := g.buffered
	g.buffered = nil
	if g.bufferTimer != nil {
		g.bufferTimer.Stop()
		g.bufferTimer = nil
	}
	g.mu.Unlock()
	for _, entry := range buffered {
		entry.cancel()
		if entry.response != nil {
			entry.response.Body.Close()
		}
	}
}

// Prebuffer follows a direct stream or the first HLS variant and segment.
// Only the opening requests are reusable. A seek or an unfamiliar playlist
// goes through the usual authenticated gateway path.
func (g *Gateway) Prebuffer(ctx context.Context, raw string) {
	g.mu.Lock()
	if g.bufferDone || g.buffered != nil {
		g.mu.Unlock()
		return
	}
	g.buffered = make(map[string]*bufferedResponse)
	// Limit the read, but keep successful buffers through a long intro.
	timeout := time.AfterFunc(10*time.Second, g.clearBuffers)
	g.mu.Unlock()
	defer timeout.Stop()
	for depth := 0; depth < 3; depth++ {
		u, err := url.Parse(raw)
		if err != nil || g.c.checkURL(u) != nil {
			return
		}
		stripKeys(u)
		key := u.String()
		g.mu.Lock()
		if g.bufferDone || g.buffered[key] != nil {
			g.mu.Unlock()
			return
		}
		requestCtx, cancel := context.WithCancel(ctx)
		g.buffered[key] = &bufferedResponse{cancel: cancel}
		g.mu.Unlock()
		entry, next := g.readPrefix(requestCtx, key)
		if entry == nil {
			cancel()
			return
		}
		g.mu.Lock()
		if g.bufferDone || requestCtx.Err() != nil {
			g.mu.Unlock()
			cancel()
			entry.response.Body.Close()
			return
		}
		entry.cancel = cancel
		g.buffered[key] = entry
		g.mu.Unlock()
		if next == "" {
			return
		}
		raw = next
	}
}

// Keep the connection open so the decoder can read through the prefix and
// continue on the same stream. A short response can still be a complete segment.
func (g *Gateway) readPrefix(ctx context.Context, key string) (*bufferedResponse, string) {
	req, err := g.request(ctx, http.MethodGet, key)
	if err != nil {
		return nil, ""
	}
	req.Header.Set("Range", "bytes=0-")
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, ""
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		reader := bufio.NewReaderSize(resp.Body, 512<<10)
		data, err := reader.Peek(reader.Size())
		if len(data) >= 7 && (err == nil || err == io.EOF) {
			entry := &bufferedResponse{response: resp, reader: reader, playlist: isPlaylist(resp, data[:7])}
			if entry.playlist {
				return entry, firstMediaURL(data, resp.Request.URL)
			}
			return entry, ""
		}
	}
	resp.Body.Close()
	return nil, ""
}

// The gateway still validates and rewrites the complete playlist before
// passing it to the worker.
func firstMediaURL(data []byte, base *url.URL) string {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := base.Parse(line)
		if err == nil {
			return u.String()
		}
		break
	}
	return ""
}

func (g *Gateway) open(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		return g.client.Do(req)
	}
	rng := req.Header.Get("Range")
	g.mu.Lock()
	if g.buffered == nil {
		g.bufferDone = true
		g.mu.Unlock()
		return g.client.Do(req)
	}
	key := req.URL.String()
	entry := g.buffered[key]
	if entry == nil || entry.response == nil || entry.response.Request.Context().Err() != nil ||
		req.Header.Get("If-Range") != "" || (rng != "bytes=0-" && (rng != "" || entry.response.StatusCode != http.StatusOK)) {
		g.bufferDone = true
		g.mu.Unlock()
		g.clearBuffers()
		return g.client.Do(req)
	}
	delete(g.buffered, key)
	// A player may choose a different variant or never request a segment.
	// Bound the lifetime of any remaining responses after playback begins.
	if entry.playlist && g.bufferTimer == nil {
		g.bufferTimer = time.AfterFunc(10*time.Second, g.clearBuffers)
	}
	g.mu.Unlock()
	if !entry.playlist {
		g.clearBuffers()
	}
	// The worker owns this response now. A seek or a disconnected worker
	// must interrupt even a stalled upstream read.
	resp := entry.response
	stop := context.AfterFunc(req.Context(), entry.cancel)
	resp.Body = &claimedBody{reader: entry.reader, closer: resp.Body, cancel: entry.cancel, stop: stop}
	return resp, nil
}

type claimedBody struct {
	reader  *bufio.Reader
	closer  io.Closer
	cancel  context.CancelFunc
	stop    func() bool
	readErr error
}

func (b *claimedBody) Read(data []byte) (int, error) {
	n, err := b.reader.Read(data)
	if err != nil {
		b.readErr = err
	}
	return n, err
}

func (b *claimedBody) Close() error {
	b.stop()
	b.cancel()
	return b.closer.Close()
}

// The upstream may have closed while the intro was playing. Resume once,
// only within the original byte span, without replaying the buffered prefix.
func (g *Gateway) resumePrebuffer(w io.Writer, req *http.Request, original *http.Response, sent int64) bool {
	length := original.ContentLength
	if sent <= 0 || sent >= length || original.Uncompressed || original.Header.Get("Content-Encoding") != "" {
		return false
	}
	end := strconv.FormatInt(length-1, 10)
	total := strconv.FormatInt(length, 10)
	if original.StatusCode == http.StatusPartialContent {
		var ok bool
		total, ok = strings.CutPrefix(original.Header.Get("Content-Range"), "bytes 0-"+end+"/")
		size, err := strconv.ParseInt(total, 10, 64)
		if !ok || err != nil || size < length {
			return false
		}
	}
	offset := strconv.FormatInt(sent, 10)
	retry := req.Clone(req.Context())
	retry.Header.Set("Range", "bytes="+offset+"-"+end)
	etag := original.Header.Get("ETag")
	if etag != "" && !strings.HasPrefix(etag, "W/") {
		retry.Header.Set("If-Range", etag)
	} else if modified := original.Header.Get("Last-Modified"); modified != "" {
		retry.Header.Set("If-Range", modified)
	}
	resp, err := g.client.Do(retry)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent ||
		resp.Header.Get("Content-Range") != "bytes "+offset+"-"+end+"/"+total ||
		resp.ContentLength != length-sent || resp.Uncompressed || resp.Header.Get("Content-Encoding") != "" ||
		(etag != "" && resp.Header.Get("ETag") != etag) {
		return false
	}
	n, err := io.Copy(w, resp.Body)
	return err == nil && n == length-sent
}
