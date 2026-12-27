package jellyfin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalIntrosKeepsServerVideoOrder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/Items/title 1/Intros" || r.URL.Query().Get("userId") != testUser ||
			!strings.HasSuffix(r.Header.Get("Authorization"), `Token="TESTTOKEN"`) {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"Items":[
			{"Id":"bumper","Type":"Video","MediaType":"Video","Name":"Bumper","RunTimeTicks":40000000},
			{"Id":"title 1","Type":"Movie","MediaType":"Video"},
			{"Id":"audio","Type":"Audio","MediaType":"Audio"},
			{"Id":"clip","Type":"Trailer","MediaType":"Video"},
			{"Id":"bumper","Type":"Video"},
			{"Type":"Video","MediaType":"Video"}
		],"TotalRecordCount":6}`)
	}))
	defer server.Close()
	localIntros, err := playlistClient(t, server.URL).LocalIntros(context.Background(), "title 1")
	if err != nil {
		t.Fatal(err)
	}
	if len(localIntros) != 3 || localIntros[0].ID != "bumper" || localIntros[1].ID != "clip" || localIntros[2].ID != "bumper" || localIntros[0].Duration != 4 {
		t.Fatalf("unexpected local intro list: %+v", localIntros)
	}
}
