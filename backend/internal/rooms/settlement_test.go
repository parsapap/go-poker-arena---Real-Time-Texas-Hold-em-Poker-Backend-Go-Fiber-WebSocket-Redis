package rooms

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"go-poker-arena/internal/models"
	"go-poker-arena/internal/poker"
)

func fundedTable(t *testing.T, chips int64) (*Manager, uint) {
	t.Helper()
	m, redis := setupTest(t)
	t.Cleanup(redis.Close)
	if err := m.DB.AutoMigrate(&models.Game{}); err != nil {
		t.Fatal(err)
	}
	r, err := m.CreateRoom("table", 2, 10, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		u := models.User{Username: name, Email: name + "@example.org", Chips: chips}
		if err := m.DB.Create(&u).Error; err != nil {
			t.Fatal(err)
		}
		if err := m.Redis.SAdd(context.Background(), fmt.Sprintf("room:%d:players", r.ID), u.ID).Err(); err != nil {
			t.Fatal(err)
		}
	}
	return m, r.ID
}

func balances(t *testing.T, m *Manager) []int64 {
	t.Helper()
	var chips []int64
	if err := m.DB.Model(&models.User{}).Order("id").Pluck("chips", &chips).Error; err != nil {
		t.Fatal(err)
	}
	return chips
}

func TestRiverFoldSettlesOnceAfterWriteFailure(t *testing.T) {
	m, id := fundedTable(t, 1000)
	if _, err := m.StartGame(id); err != nil {
		t.Fatal(err)
	}
	g := m.games[id]
	act := func(action string, amount int64) error {
		return m.ProcessAction(id, g.Players[g.CurrentPosition].ID, action, amount)
	}
	for i := 0; i < 6; i++ {
		action := "check"
		if i == 0 {
			action = "call"
		}
		if err := act(action, 0); err != nil {
			t.Fatal(err)
		}
	}
	if g.Phase != poker.PhaseRiver {
		t.Fatalf("phase=%s", g.Phase)
	}
	if err := act("raise", 20); err != nil {
		t.Fatal(err)
	}
	if err := m.DB.Exec(`CREATE TRIGGER fail_write BEFORE UPDATE OF chips ON users WHEN NEW.id=2 BEGIN SELECT RAISE(ABORT, 'offline'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := act("fold", 0); err == nil {
		t.Fatal("accepted partial settlement")
	}
	money := balances(t, m)
	var stored models.Game
	if err := m.DB.First(&stored, g.ID).Error; err != nil {
		t.Fatal(err)
	}
	if money[0] != 1000 || money[1] != 1000 || stored.Status != "active" || !m.HasGame(id) {
		t.Fatalf("lost pending settlement: chips=%v, status=%s", money, stored.Status)
	}
	if err := m.DB.Exec(`DROP TRIGGER fail_write`).Error; err != nil {
		t.Fatal(err)
	}
	m = NewManager(m.DB, m.Redis)
	if err := m.RestoreActiveGames(); err != nil {
		t.Fatal(err)
	}
	money = balances(t, m)
	if money[0] != 980 || money[1] != 1020 || m.HasGame(id) {
		t.Fatalf("incorrect balances after retry: %v", money)
	}
	if err := m.ForceEndGame(id); err == nil {
		t.Fatal("settled hand still live")
	}
}

func TestRestoreHandContinuesWithSameDeckAndTurn(t *testing.T) {
	m, id := fundedTable(t, 1000)
	if _, err := m.StartGame(id); err != nil {
		t.Fatal(err)
	}
	if err := m.ProcessAction(id, 1, "call", 0); err != nil {
		t.Fatal(err)
	}
	before := m.games[id]
	if err := m.Redis.Del(context.Background(), fmt.Sprintf("room:%d:players", id)).Err(); err != nil {
		t.Fatal(err)
	}
	restored := NewManager(m.DB, m.Redis)
	if err := restored.RestoreActiveGames(); err != nil {
		t.Fatal(err)
	}
	if err := restored.JoinSocket(id, 2); err != nil {
		t.Fatal(err)
	}
	if err := restored.JoinSocket(id, 999); err == nil {
		t.Fatal("restored hand admitted an unseated account")
	}
	if ids, err := restored.GetRoomPlayers(id); err != nil || len(ids) != 2 {
		t.Fatalf("restored seats: %v, %v", ids, err)
	}
	after := restored.games[id]
	if !reflect.DeepEqual(before, after) {
		t.Fatal("restored hand differs from saved hand")
	}
	wantFlop := append([]poker.Card(nil), before.Deck.Cards[:3]...)
	if err := restored.ProcessAction(id, 2, "check", 0); err != nil {
		t.Fatal(err)
	}
	if after.Phase != poker.PhaseFlop || !reflect.DeepEqual(after.CommunityCards, wantFlop) {
		t.Fatal("resumed hand did not use the original next three cards")
	}
}

func TestFailedCheckpointLeavesTurnUnchanged(t *testing.T) {
	m, id := fundedTable(t, 1000)
	if _, err := m.StartGame(id); err != nil {
		t.Fatal(err)
	}
	if err := m.DB.Exec(`CREATE TRIGGER reject_checkpoint BEFORE UPDATE OF snapshot ON games BEGIN SELECT RAISE(ABORT, 'offline'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := m.ProcessAction(id, 1, "call", 0); err == nil {
		t.Fatal("accepted a move that could not be saved")
	}
	g := m.games[id]
	if g.CurrentPosition != 0 || g.Players[0].Bet != 10 || g.Players[0].Chips != 990 {
		t.Fatal("failed move changed live state")
	}
}

func TestConcurrentTablesAndCancellation(t *testing.T) {
	m, first := fundedTable(t, 1000)
	second, err := m.CreateRoom("second", 2, 10, 20)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Redis.SAdd(context.Background(), fmt.Sprintf("room:%d:players", second.ID), 1, 2).Err(); err != nil {
		t.Fatal(err)
	}
	started := make(chan uint, 2)
	for _, id := range []uint{first, second.ID} {
		go func(id uint) {
			if _, err := m.StartGame(id); err != nil {
				started <- 0
			} else {
				started <- id
			}
		}(id)
	}
	a, b := <-started, <-started
	if (a == 0) == (b == 0) {
		t.Fatalf("expected one active hand, got %d %d", a, b)
	}
	id := a + b
	if err := m.CloseRoom(id); err != nil {
		t.Fatal(err)
	}
	money := balances(t, m)
	if money[0] != 1000 || money[1] != 1000 {
		t.Fatalf("lost blind on cancellation: %v", money)
	}
	if _, err := m.StartGame(first + second.ID - id); err != nil {
		t.Fatal("seat not released:", err)
	}
}

func TestJoinSocketRestoresOnlySeatedPlayersCards(t *testing.T) {
	m, roomID := fundedTable(t, 1000)
	if _, err := m.StartGame(roomID); err != nil {
		t.Fatal(err)
	}
	if err := m.JoinSocket(roomID, 999); err == nil {
		t.Fatal("unseated user joined active hand")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	channel := fmt.Sprintf("deal:%d:1", roomID)
	sub := m.Redis.Subscribe(ctx, channel)
	defer sub.Close()
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.JoinSocket(roomID, 1); err != nil {
		t.Fatal(err)
	}
	msg, err := sub.ReceiveMessage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Type string `json:"type"`
		Game struct {
			Players         []poker.Player  `json:"players"`
			CurrentPosition int             `json:"current_position"`
			Phase           poker.GamePhase `json:"phase"`
		} `json:"game"`
	}
	if err := json.Unmarshal([]byte(msg.Payload), &state); err != nil {
		t.Fatal(err)
	}
	if state.Type != "joined" || state.Game.Phase != poker.PhasePreFlop || len(state.Game.Players) != 2 || state.Game.Players[state.Game.CurrentPosition].ID != 1 {
		t.Fatalf("incorrect recovery state: %+v", state)
	}
	for _, p := range state.Game.Players {
		if (p.ID == 1 && len(p.HoleCards) != 2) || (p.ID != 1 && len(p.HoleCards) != 0) {
			t.Fatalf("incorrect cards for seat %d", p.ID)
		}
	}
}

func TestBothBlindStacksSettleAtStart(t *testing.T) {
	m, id := fundedTable(t, 5)
	r, err := m.StartGame(id)
	if err != nil {
		t.Fatal(err)
	}
	money := balances(t, m)
	if r.Status != "finished" || m.HasGame(id) || money[0]+money[1] != 10 {
		t.Fatalf("stuck blind-only hand: %v, chips=%v", r.Status, money)
	}
}
