package realtime

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"zekumo/internal/auth"
)

type gatedHijack struct {
	http.ResponseWriter
	entered chan struct{}
	resume  chan struct{}
}

func (w gatedHijack) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	close(w.entered)
	<-w.resume
	return w.ResponseWriter.(http.Hijacker).Hijack()
}

func TestShutdownIncludesInFlightWebSocketUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	issuer := auth.NewTokenIssuer("synthetic-session-test", time.Hour)
	h := NewHub(nil, issuer)
	entered, resume := make(chan struct{}), make(chan struct{})
	secure := (&auth.Handler{Issuer: issuer}).Middleware(auth.RolePlayer, http.HandlerFunc(h.ServeWS))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { secure.ServeHTTP(gatedHijack{w, entered, resume}, r) }))
	defer srv.Close()
	tok, err := issuer.IssuePlayer("fixture-player", "fixture-game", "Fixture")
	if err != nil {
		t.Fatal(err)
	}
	addr := "ws" + strings.TrimPrefix(srv.URL, "http") + "?token=" + tok
	done := make(chan error, 1)
	go func() {
		c, _, err := websocket.DefaultDialer.DialContext(ctx, addr, nil)
		if err == nil {
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _, err = c.ReadMessage()
		}
		done <- err
	}()
	<-entered
	drained := h.beginShutdown()
	select {
	case <-drained:
		t.Error("marked drained while handshake still reserved")
	default:
	}
	close(resume)
	if err := <-done; err == nil {
		t.Fatal("upgrading socket was accepted into the stopped hub")
	}
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(h.games); n != 0 {
		t.Fatalf("%d spaces after draining", n)
	}
	req := httptest.NewRequest("GET", "http://unit.invalid/?token="+tok, nil)
	rec := httptest.NewRecorder()
	secure.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("new handshake after stop: %d", rec.Code)
	}
}

func TestShutdownReclaimsEstablishedRoomsAndQueues(t *testing.T) {
	issuer := auth.NewTokenIssuer("synthetic-shutdown-test", time.Hour)
	h := NewHub(nil, issuer)
	secure := (&auth.Handler{Issuer: issuer}).Middleware(auth.RolePlayer, http.HandlerFunc(h.ServeWS))
	srv := httptest.NewServer(secure)
	defer srv.Close()
	for _, g := range []string{"game-a", "game-b"} {
		tok, err := issuer.IssuePlayer("same-player", g, "Fixture")
		if err != nil {
			t.Fatal(err)
		}
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"?token="+tok, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var env Envelope
		if err := c.ReadJSON(&env); err != nil || env.Type != "welcome" {
			t.Fatalf("welcome %v, %v", env, err)
		}
		if err := c.WriteJSON(map[string]any{"type": "room.create", "data": map[string]any{"name": g}}); err != nil {
			t.Fatal(err)
		}
		if err := c.ReadJSON(&env); err != nil || env.Type != "room.created" {
			t.Fatalf("create %v, %v", env, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.games) != 0 || h.queuedBytes.Load() != 0 {
		t.Fatalf("spaces=%d bytes=%d", len(h.games), h.queuedBytes.Load())
	}
}

func TestDispatchStopsMutatingRoomOnceDrainBegins(t *testing.T) {
	h := NewHub(nil, nil)
	c := regressionClient(h, "fixture", "player")
	regressionDispatch(h, c, "room.create", map[string]any{"name": "unit"})
	room := c.room
	h.beginShutdown()
	regressionDispatch(h, c, "room.state", map[string]int{"x": 1})
	if len(room.states) != 0 {
		t.Fatal("frame changed room after shutdown began")
	}
	h.disconnect(c)
}

func TestResubscribingAtChannelLimitIsIdempotent(t *testing.T) {
	h := NewHub(nil, nil)
	c := regressionClient(h, "fixture", "player")
	for n := 0; n < 32; n++ {
		regressionDispatch(h, c, "chat.sub", map[string]string{"channel": fmt.Sprintf("c%d", n)})
		regressionMessage(t, c, "chat.subbed")
	}
	regressionDispatch(h, c, "chat.sub", map[string]string{"channel": "c1"})
	regressionMessage(t, c, "chat.subbed")
	regressionDispatch(h, c, "chat.sub", map[string]string{"channel": "extra"})
	regressionMessage(t, c, "error")
	if len(c.subs) != 32 || len(h.games[c.gameID].channels) != 32 {
		t.Fatal("subscription limit or identity changed")
	}
}
