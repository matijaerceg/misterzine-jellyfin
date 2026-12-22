package jellyfin

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// playlistFields are what a playlist's row and a queued title need: the
// listing fields, which count a title's versions and measure its picture.
const playlistFields = listFields

// VideoPlaylists lists the signed-in user's video playlists (GET /Items
// with includeItemTypes=Playlist), by name. A playlist says what it holds
// in MediaType; the ones that name another kind (music, photos, books) are
// left out. One with no kind, or Unknown, is listed: its entries are
// filtered to the movies and episodes anyway.
func (c *Client) VideoPlaylists(ctx context.Context) ([]*Item, error) {
	q := url.Values{"includeItemTypes": {"Playlist"}, "recursive": {"true"}, "sortBy": {"SortName"},
		"fields": {"SortName,Overview,ChildCount,RecursiveItemCount"}}
	return c.orderedItems(ctx, "/Items", q, func(x *dto) *Item {
		if x.Type != "Playlist" || x.ID == "" || !videoPlaylistKind(x.MediaType) {
			return nil
		}
		it := x.item()
		it.Type, it.Key = "playlist", ""
		it.Leaves = x.ChildCount
		return it
	})
}

func videoPlaylistKind(mediaType string) bool {
	return mediaType == "" || strings.EqualFold(mediaType, "Video") || strings.EqualFold(mediaType, "Unknown")
}

// PlaylistItems lists a playlist's movies and episodes (GET
// /Playlists/{id}/Items) in the server's order, including repeat
// appearances of the same title. Entries the app cannot play are left out.
func (c *Client) PlaylistItems(ctx context.Context, playlistID string) ([]*Item, error) {
	path := "/Playlists/" + url.PathEscape(playlistID) + "/Items"
	return c.orderedItems(ctx, path, url.Values{"fields": {playlistFields}}, func(x *dto) *Item {
		if x.ID == "" {
			return nil
		}
		it := x.item()
		if !it.Playable() {
			return nil
		}
		return it
	})
}

// orderedItems reads the whole listing a page at a time, in the server's
// order, or returns an error. Paging counts the server's rows, including
// any that choose skips, so a repeated id is a valid entry.
func (c *Client) orderedItems(ctx context.Context, path string, q url.Values, choose func(*dto) *Item) ([]*Item, error) {
	const page, pages = 500, 100 // a server that never ends its listing is refused
	q = c.prepare(path, q)
	q.Set("limit", itoa(page))
	q.Set("enableTotalRecordCount", "true")
	var out []*Item
	start := 0
	for range pages {
		q.Set("startIndex", itoa(start))
		data, err := c.do(ctx, c.http, "GET", path, q, nil, true, 0)
		if err != nil {
			return nil, err
		}
		l, err := decodeListing(data)
		if err != nil {
			return nil, fmt.Errorf("GET %s: %w", pathOnly(path), err)
		}
		for i := range l.Items {
			if it := choose(&l.Items[i]); it != nil {
				out = append(out, it)
			}
		}
		n := len(l.Items)
		start += n
		// Without a total a short page is the last. With one, a server may
		// cap each page below the amount requested, so the listing runs
		// until the rows reach it.
		if l.Total > 0 && start >= l.Total || l.Total == 0 && n != page {
			return out, nil
		}
		if n == 0 {
			return nil, fmt.Errorf("%s: listing ended before item %d", pathOnly(path), l.Total)
		}
	}
	return nil, fmt.Errorf("%s: listing exceeded %d pages", pathOnly(path), pages)
}
