package websocket

import (
	"encoding/json"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"testing"
)

func setupTestRedis(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("Failed to start miniredis: %v", err)
	}

	client := redis.NewClient(&redis.Options{
		Addr: mr.Addr(),
	})

	return client, mr
}

func TestNewHub(t *testing.T) {
	client, mr := setupTestRedis(t)
	defer mr.Close()

	hub := NewHub(client)

	if hub == nil {
		t.Error("NewHub should not return nil")
	}

	if hub.Clients == nil {
		t.Error("Clients map should be initialized")
	}

	if hub.Rooms == nil {
		t.Error("Rooms map should be initialized")
	}

	if hub.Broadcast == nil {
		t.Error("Broadcast channel should be initialized")
	}

	if hub.Register == nil {
		t.Error("Register channel should be initialized")
	}

	if hub.Unregister == nil {
		t.Error("Unregister channel should be initialized")
	}

	if hub.Redis == nil {
		t.Error("Redis client should not be nil")
	}
}

func TestDealOnlyReachesOwnerInRoom(t *testing.T) {
	h := NewHub(nil)
	owner := &Client{UserID: 1, Send: make(chan []byte, 8)}
	opponent := &Client{UserID: 2, Send: make(chan []byte, 8)}
	otherRoom := &Client{UserID: 1, Send: make(chan []byte, 8)}
	h.Rooms["7"] = map[*Client]bool{owner: true, opponent: true}
	h.Rooms["8"] = map[*Client]bool{otherRoom: true}

	deal := `{"type":"deal","room_id":"7","player_id":1,"hole_cards":["As","Kh"]}`
	for _, channel := range []string{"room:7", "deal:7:2", "deal:8:1", "deal:7:1"} {
		h.routeEvent(&redis.Message{Channel: channel, Payload: deal})
	}
	snapshot := `{"type":"joined","room_id":"7","player_id":1,"game":{"players":[{"id":1,"hole_cards":["As","Kh"]}]}}`
	for _, channel := range []string{"room:7", "deal:7:2", "deal:8:1", "deal:7:1"} {
		h.routeEvent(&redis.Message{Channel: channel, Payload: snapshot})
	}
	h.routeEvent(&redis.Message{Channel: "room:7", Payload: `{"type":"playerTurn","room_id":"7","player_id":1}`})

	for c, want := range map[*Client][]string{owner: {"deal", "joined", "playerTurn"}, opponent: {"playerTurn"}, otherRoom: {}} {
		if n := len(c.Send); n != len(want) {
			t.Fatalf("user %d received %d frames, want %v", c.UserID, n, want)
		}
		for _, typ := range want {
			var got Message
			if err := json.Unmarshal(<-c.Send, &got); err != nil || got.Type != typ || (got.HoleCards != nil) != (typ == "deal") {
				t.Fatalf("user %d: got %+v, err %v; want %s", c.UserID, got, err, typ)
			}
		}
	}
}

func TestMessage(t *testing.T) {
	msg := &Message{
		Type:     "test",
		RoomID:   "room1",
		UserID:   1,
		Username: "player1",
		Payload:  map[string]interface{}{"key": "value"},
	}

	if msg.Type != "test" {
		t.Errorf("Expected type 'test', got '%s'", msg.Type)
	}

	if msg.RoomID != "room1" {
		t.Errorf("Expected RoomID 'room1', got '%s'", msg.RoomID)
	}

	if msg.UserID != 1 {
		t.Errorf("Expected UserID 1, got %d", msg.UserID)
	}

	if msg.Username != "player1" {
		t.Errorf("Expected Username 'player1', got '%s'", msg.Username)
	}
}
