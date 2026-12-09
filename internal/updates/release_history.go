package updates

import (
	"net/http"
	"net/url"
	"strconv"

	"zekumo/internal/httpx"
	"zekumo/internal/repo"
)

const defaultReleaseHistoryPage = 50

type historyPagination struct {
	enabled bool
	limit   int
	before  int64
}

func parseHistoryPagination(q url.Values) (historyPagination, error) {
	if !q.Has("limit") && !q.Has("before_id") {
		return historyPagination{}, nil
	}
	p := historyPagination{enabled: true, limit: defaultReleaseHistoryPage}
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > repo.MaxReleaseHistoryPage {
			return historyPagination{}, repo.ErrInvalidReleaseHistoryPage
		}
		p.limit = n
	}
	if q.Has("before_id") {
		id, err := strconv.ParseInt(q.Get("before_id"), 10, 64)
		if err != nil || id < 1 {
			return historyPagination{}, repo.ErrInvalidReleaseHistoryPage
		}
		p.before = id
	}
	return p, nil
}

type releaseHistoryResponse struct {
	Releases     []repo.Release `json:"releases"`
	NextBeforeID string         `json:"next_before_id,omitempty"`
}

func (h *Handler) serveReleaseHistory(w http.ResponseWriter, r *http.Request, gameID string, publicOnly bool) {
	p, err := parseHistoryPagination(r.URL.Query())
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_pagination", "limit must be 1..100 and before_id must be a positive release ID")
		return
	}
	var out releaseHistoryResponse
	if !p.enabled {
		out.Releases, err = h.Releases.ListByGame(r.Context(), gameID, publicOnly)
	} else {
		var page repo.ReleaseHistoryPage
		page, err = h.Releases.ListHistoryPage(r.Context(), gameID, publicOnly, p.limit, p.before)
		out.Releases = page.Releases
		if page.NextBeforeID != 0 {
			// A decimal string can make an exact round trip through web clients.
			out.NextBeforeID = strconv.FormatInt(page.NextBeforeID, 10)
		}
	}
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}
