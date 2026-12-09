package updates

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"zekumo/internal/repo"
)

func TestReleaseHistoryPaginationOption(t *testing.T) {
	for _, c := range []struct {
		name, query string
		want        historyPagination
		bad         bool
	}{
		{"legacy with no pagination", "", historyPagination{}, false},
		{"unrelated query preserves legacy", "view=history", historyPagination{}, false},
		{"client chooses a small page", "limit=3", historyPagination{enabled: true, limit: 3}, false},
		{"documented maximum", "limit=100", historyPagination{enabled: true, limit: 100}, false},
		{"cursor only uses default", "before_id=24", historyPagination{enabled: true, limit: 50, before: 24}, false},
		{"decimal cursor stays exact above JS range", "before_id=9223372036854775807", historyPagination{enabled: true, limit: 50, before: 9223372036854775807}, false},
		{"zero is not a page size", "limit=0", historyPagination{}, true},
		{"over maximum", "limit=101", historyPagination{}, true},
		{"empty cursor not a continuation", "limit=2&before_id=", historyPagination{}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, err := url.ParseQuery(c.query)
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseHistoryPagination(q)
			if c.bad {
				if !errors.Is(err, repo.ErrInvalidReleaseHistoryPage) {
					t.Fatalf("want pagination error, got %v", err)
				}
			} else if err != nil || got != c.want {
				t.Fatalf("got %+v %v vs %+v", got, err, c.want)
			}
		})
	}
}

func getHistoryPage(t *testing.T, mux http.Handler, path string) (fixtureHistoryPage, map[string]json.RawMessage) {
	t.Helper()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
	var out fixtureHistoryPage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	return out, fields
}
func releaseHistoryIDs(rs []repo.Release) []int64 {
	out := make([]int64, 0, len(rs))
	for _, v := range rs {
		out = append(out, v.ID)
	}
	return out
}

func TestReleaseHistoryPagingMatchesEstablishedOrderAndVisibility(t *testing.T) {
	for _, mode := range []string{"public", "management-list"} {
		t.Run(mode, func(t *testing.T) {
			h, game, db := historyFixture(t)
			ctx := t.Context()
			mux := historyMux(h)
			if err := addHistory(ctx, db, game.ID, 15); err != nil {
				t.Fatal(err)
			}
			path := "/history/" + game.ID
			expect := 15
			if mode == "public" {
				path = "/v1/apps/" + game.AppID + "/releases"
				expect = 9
			}
			legacy, fields := getHistoryPage(t, mux, path)
			if len(fields) != 1 || len(legacy.Releases) != expect || legacy.Next != "" {
				t.Fatalf("changed legacy shape or visible rows: %+v", fields)
			}
			first, _ := getHistoryPage(t, mux, path+"?limit=3")
			if len(first.Releases) != 3 || first.Next != strconv.FormatInt(first.Releases[2].ID, 10) {
				t.Fatalf("bad continuation %+v", first)
			}
			var newerID int64
			if err := db.QueryRow(ctx, `INSERT INTO releases (game_id,channel,version,status,published_at)
				VALUES($1,'stable','2.0.0','published',now()) RETURNING id`, game.ID).Scan(&newerID); err != nil {
				t.Fatal(err)
			}
			received := append([]int64(nil), releaseHistoryIDs(first.Releases)...)
			for page := first; page.Next != ""; {
				if len(received) > expect {
					t.Fatal("continuation repeated a row")
				}
				before := len(received)
				page, _ = getHistoryPage(t, mux, path+"?limit=3&before_id="+page.Next)
				if len(page.Releases) == 0 || len(received)+len(page.Releases) <= before {
					t.Fatal("empty continuation before end of history")
				}
				received = append(received, releaseHistoryIDs(page.Releases)...)
			}
			if want := releaseHistoryIDs(legacy.Releases); !reflect.DeepEqual(received, want) {
				t.Fatalf("continued history %v want %v", received, want)
			}
			refreshed, _ := getHistoryPage(t, mux, path+"?limit=1")
			if len(refreshed.Releases) != 1 || refreshed.Releases[0].ID != newerID {
				t.Fatalf("refresh did not include new release %+v", refreshed)
			}
			empty, fields := getHistoryPage(t, mux, path+"?limit=10&before_id=1")
			if len(empty.Releases) != 0 || string(fields["releases"]) != "[]" || len(fields) != 1 {
				t.Fatalf("empty page shape %+v", fields)
			}
		})
	}
}

func TestReleaseHistoryBadPageSizeResponse(t *testing.T) {
	h, game, _ := historyFixture(t)
	resp := httptest.NewRecorder()
	historyMux(h).ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), "GET", "/v1/apps/"+game.AppID+"/releases?limit=101", nil))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", resp.Code, resp.Body)
	}
	var msg struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &msg); err != nil || msg.Error.Code != "bad_pagination" {
		t.Fatalf("response %q, %v", resp.Body, err)
	}
}
