//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type player struct {
	ID    uint   `json:"id"`
	Token string `json:"-"`
}

type event struct {
	Type      string            `json:"type"`
	PlayerID  uint              `json:"player_id"`
	HoleCards []json.RawMessage `json:"hole_cards"`
	Message   string            `json:"message"`
	Data      json.RawMessage   `json:"data"`
	Game      struct {
		Phase   string `json:"phase"`
		Pot     int64  `json:"pot"`
		Players []struct {
			ID        uint              `json:"id"`
			HoleCards []json.RawMessage `json:"hole_cards"`
		} `json:"players"`
		CurrentPosition int `json:"current_position"`
	} `json:"game"`
	Winners []struct {
		PlayerID uint  `json:"player_id"`
		Amount   int64 `json:"amount"`
	} `json:"winners"`
}

func TestTwoPlayerHand(t *testing.T) {
	baseURL := os.Getenv("POKER_TEST_URL")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8080"
	}
	client := &http.Client{Timeout: 5 * time.Second}
	request := func(method, path, token string, payload, dst any, want int) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(method, baseURL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: status %d, want %d", method, path, resp.StatusCode, want)
		}
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			t.Fatal(err)
		}
	}

	var players [2]player
	for i := range players {
		name := fmt.Sprintf("e2e_%x_%d", time.Now().UnixNano(), i)
		var auth struct {
			User  player
			Token string
		}
		request(http.MethodPost, "/auth/signup", "", map[string]string{"username": name, "email": name + "@example.test", "password": "test-only-password"}, &auth, http.StatusCreated)
		players[i] = player{ID: auth.User.ID, Token: auth.Token}
	}
	var room struct{ ID uint }
	request(http.MethodPost, "/api/rooms", players[0].Token, map[string]any{"name": "Integration table", "max_players": 2, "small_blind": 10, "big_blind": 20}, &room, http.StatusCreated)

	read := func(conn *websocket.Conn, p player, want string) event {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		for {
			var msg event
			if err := conn.ReadJSON(&msg); err != nil {
				t.Fatalf("player %d waiting for %s: %v", p.ID, want, err)
			}
			if msg.Type == "error" {
				t.Fatalf("player %d: %s %s", p.ID, msg.Message, msg.Data)
			}
			if len(msg.HoleCards) != 0 && msg.PlayerID != p.ID {
				t.Fatal("received opponent's private deal")
			}
			for _, seat := range msg.Game.Players {
				if seat.ID != p.ID && len(seat.HoleCards) != 0 {
					t.Fatal("received opponent's private hand state")
				}
			}
			if msg.Type == want {
				return msg
			}
		}
	}
	write := func(conn *websocket.Conn, body any) {
		t.Helper()
		if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteJSON(body); err != nil {
			t.Fatal(err)
		}
	}
	join := func(p player) *websocket.Conn {
		t.Helper()
		u, err := url.Parse(baseURL)
		if err != nil {
			t.Fatal(err)
		}
		if u.Scheme == "https" {
			u.Scheme = "wss"
		} else {
			u.Scheme = "ws"
		}
		u.Path = "/ws"
		u.RawQuery = url.Values{"room_id": {strconv.FormatUint(uint64(room.ID), 10)}}.Encode()
		dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
		conn, _, err := dialer.Dial(u.String(), http.Header{"Authorization": {"Bearer " + p.Token}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		write(conn, map[string]string{"type": "join"})
		return conn
	}
	act := func(conn *websocket.Conn, action string) {
		write(conn, map[string]any{"type": "action", "payload": map[string]string{"action": action}})
	}

	var sockets [2]*websocket.Conn
	for i, p := range players {
		sockets[i] = join(p)
		read(sockets[i], p, "joined")
	}
	first := 0
	for i, p := range players {
		if msg := read(sockets[i], p, "deal"); len(msg.HoleCards) != 2 {
			t.Fatal("missing private cards")
		}
		state := read(sockets[i], p, "gameState").Game
		if state.Pot != 30 || state.Phase != "preflop" || len(state.Players) != 2 {
			t.Fatalf("unexpected initial state: %+v", state)
		}
		if i == 0 && state.Players[state.CurrentPosition].ID != p.ID {
			first = 1
		}
	}
	second := 1 - first
	act(sockets[first], "call")
	for i, p := range players {
		state := read(sockets[i], p, "player_action").Game
		if state.Pot != 40 || state.Phase != "preflop" || state.Players[state.CurrentPosition].ID != players[second].ID {
			t.Fatalf("wrong state after call: %+v", state)
		}
	}

	sockets[second].Close()
	sockets[second] = join(players[second])
	restored := read(sockets[second], players[second], "joined").Game
	if restored.Pot != 40 || len(restored.Players) != 2 || len(restored.Players[restored.CurrentPosition].HoleCards) != 2 {
		t.Fatalf("incomplete reconnect state: %+v", restored)
	}
	act(sockets[second], "check")
	for i, p := range players {
		state := read(sockets[i], p, "player_action").Game
		if state.Phase != "flop" || state.Pot != 40 {
			t.Fatalf("wrong flop: %+v", state)
		}
	}
	act(sockets[second], "fold")
	for i, p := range players {
		msg := read(sockets[i], p, "game_end")
		if len(msg.Winners) != 1 || msg.Winners[0].PlayerID != players[first].ID || msg.Winners[0].Amount != 40 {
			t.Fatalf("unexpected winners: %+v", msg.Winners)
		}
		var stats struct{ Chips int64 }
		want := int64(980)
		if i == first {
			want = 1020
		}
		request(http.MethodGet, fmt.Sprintf("/api/users/%d/stats", p.ID), p.Token, nil, &stats, http.StatusOK)
		if stats.Chips != want {
			t.Fatalf("player %d chips=%d, want %d", p.ID, stats.Chips, want)
		}
	}
}
