package rooms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/redis/go-redis/v9"
	"go-poker-arena/internal/anticheat"
	"go-poker-arena/internal/models"
	"go-poker-arena/internal/poker"
	"gorm.io/gorm"
	"strings"
	"sync"
	"time"
)

type Manager struct {
	DB    *gorm.DB
	Redis *redis.Client
	// mu guards both membership in games and the hands themselves.
	games map[uint]*poker.Game
	mu    sync.RWMutex
}

// roomCacheTTL bounds how long a cached room snapshot may be stale. Room
// metadata is also invalidated explicitly on update (see cacheRoom /
// invalidateRoomCache), but a TTL provides a safety net so cache entries can
// never leak or remain stale indefinitely.
const roomCacheTTL = 10 * time.Minute

func NewManager(db *gorm.DB, redisClient *redis.Client) *Manager {
	return &Manager{
		DB:    db,
		Redis: redisClient,
		games: make(map[uint]*poker.Game),
	}
}

func (m *Manager) RestoreActiveGames() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []models.Game
	if err := m.DB.Where("status = ?", "active").Find(&rows).Error; err != nil {
		return err
	}
	ctx := context.Background()
	players := make(map[uint]bool)
	rooms := make(map[uint]bool)
	for _, row := range rows {
		if len(row.Snapshot) == 0 {
			// Older servers never checkpointed active hands or debited stored balances.
			if err := m.DB.Transaction(func(tx *gorm.DB) error {
				if err := updateOne(tx.Model(&row).Update("status", "cancelled")); err != nil {
					return err
				}
				return tx.Model(&models.Room{}).Where("id = ? AND status = ?", row.RoomID, "playing").Update("status", "finished").Error
			}); err != nil {
				return err
			}
			m.invalidateRoomCache(ctx, row.RoomID)
			continue
		}
		game, err := poker.RestoreCheckpoint(row.Snapshot)
		if err != nil || game.RoomID != row.RoomID || rooms[row.RoomID] {
			return fmt.Errorf("invalid checkpoint for game %d in room %d", row.ID, row.RoomID)
		}
		rooms[row.RoomID] = true
		game.ID = row.ID
		for _, p := range game.Players {
			if players[p.ID] {
				return fmt.Errorf("player %d has multiple active hands", p.ID)
			}
			players[p.ID] = true
		}
		if game.Phase == poker.PhaseShowdown || game.Phase == poker.PhaseFinished {
			if err := m.finishGame(game, nil); err != nil {
				return err
			}
			continue
		}
		m.games[row.RoomID] = game
		m.invalidateRoomCache(ctx, row.RoomID)
	}
	return nil
}

func (m *Manager) HasGame(roomID uint) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.games[roomID] != nil
}

// roomCacheKey returns the Redis key holding the cached room snapshot.
func roomCacheKey(roomID uint) string {
	return fmt.Sprintf("room:%d", roomID)
}

// cacheRoom writes the room snapshot to Redis with a bounded TTL.
func (m *Manager) cacheRoom(ctx context.Context, room *models.Room) {
	roomData, err := json.Marshal(room)
	if err != nil {
		return
	}
	m.Redis.Set(ctx, roomCacheKey(room.ID), roomData, roomCacheTTL)
}

// invalidateRoomCache removes a stale room snapshot so the next read
// repopulates it from the database. Call this whenever room state changes.
func (m *Manager) invalidateRoomCache(ctx context.Context, roomID uint) {
	m.Redis.Del(ctx, roomCacheKey(roomID))
}

// RoomConfig holds the parameters needed to create a room. It is validated by
// ValidateRoomConfig before a room is persisted.
type RoomConfig struct {
	Name       string
	MaxPlayers int
	SmallBlind int64
	BigBlind   int64
}

func (m *Manager) CreateRoom(name string, maxPlayers int, smallBlind, bigBlind int64) (*models.Room, error) {
	cfg := RoomConfig{
		Name:       name,
		MaxPlayers: maxPlayers,
		SmallBlind: smallBlind,
		BigBlind:   bigBlind,
	}
	if err := ValidateRoomConfig(cfg); err != nil {
		return nil, err
	}

	room := &models.Room{
		Name:       cfg.Name,
		MaxPlayers: cfg.MaxPlayers,
		SmallBlind: cfg.SmallBlind,
		BigBlind:   cfg.BigBlind,
		Status:     "waiting",
	}

	if err := m.DB.Create(room).Error; err != nil {
		return nil, err
	}

	ctx := context.Background()
	m.cacheRoom(ctx, room)

	return room, nil
}

// maxAllowedBlind caps blind sizes to a sane upper bound so a typo can't create
// a table with absurd stakes.
const maxAllowedBlind = int64(1_000_000)

// ErrInvalidRoomConfig wraps all room-validation failures so callers (e.g. the
// HTTP handler) can distinguish a client input error from an internal error
// and respond with the appropriate status code.
var ErrInvalidRoomConfig = errors.New("invalid room configuration")

// ValidateRoomConfig enforces sane room parameters at creation time so that
// invalid games (e.g. a single-seat table, non-positive blinds, or a big blind
// not larger than the small blind) can never be persisted. All failures wrap
// ErrInvalidRoomConfig.
func ValidateRoomConfig(cfg RoomConfig) error {
	switch {
	case strings.TrimSpace(cfg.Name) == "":
		return fmt.Errorf("%w: room name is required", ErrInvalidRoomConfig)
	case cfg.MaxPlayers < 2 || cfg.MaxPlayers > 9:
		return fmt.Errorf("%w: max_players must be between 2 and 9", ErrInvalidRoomConfig)
	case cfg.SmallBlind <= 0:
		return fmt.Errorf("%w: small_blind must be positive", ErrInvalidRoomConfig)
	case cfg.BigBlind <= cfg.SmallBlind:
		return fmt.Errorf("%w: big_blind must be greater than small_blind", ErrInvalidRoomConfig)
	case cfg.BigBlind > maxAllowedBlind:
		return fmt.Errorf("%w: big_blind must not exceed %d", ErrInvalidRoomConfig, maxAllowedBlind)
	}
	return nil
}

func (m *Manager) GetRoom(roomID uint) (*models.Room, error) {
	ctx := context.Background()
	key := roomCacheKey(roomID)

	val, err := m.Redis.Get(ctx, key).Result()
	if err == nil {
		var room models.Room
		if err := json.Unmarshal([]byte(val), &room); err == nil {
			return &room, nil
		}
	}

	var room models.Room
	if err := m.DB.First(&room, roomID).Error; err != nil {
		return nil, err
	}

	m.cacheRoom(ctx, &room)

	return &room, nil
}

func (m *Manager) ListRooms() ([]models.Room, error) {
	var rooms []models.Room
	if err := m.DB.Where("status != ?", "finished").Find(&rooms).Error; err != nil {
		return nil, err
	}
	return rooms, nil
}

func (m *Manager) JoinRoom(roomID, userID uint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.joinRoom(roomID, userID)
}

func (m *Manager) JoinSocket(roomID, userID uint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.joinRoom(roomID, userID); err != nil {
		return err
	}
	msg := map[string]interface{}{"type": "joined", "room_id": fmt.Sprint(roomID), "player_id": userID}
	if game := m.games[roomID]; game != nil {
		state := anticheat.GetPartialGameState(game, userID)
		if game.Phase == poker.PhaseShowdown {
			for _, player := range state["players"].([]map[string]interface{}) {
				if player["id"] != userID {
					delete(player, "hole_cards")
				}
			}
		}
		msg["game"] = state
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	// Publishing under the hand lock orders recovery with subsequent game events.
	return m.Redis.Publish(context.Background(), fmt.Sprintf("deal:%d:%d", roomID, userID), data).Err()
}

func (m *Manager) joinRoom(roomID, userID uint) error {
	ctx := context.Background()
	key := fmt.Sprintf("room:%d:players", roomID)

	if game := m.games[roomID]; game != nil {
		if game.GetPlayer(userID) == nil {
			return errors.New("you do not have a seat in this hand")
		}
		return nil
	}
	room, err := m.GetRoom(roomID)
	if err != nil {
		return err
	}
	if room.Status != "waiting" {
		return errors.New("room is not waiting")
	}

	// Add the player first, then read the authoritative member count. Reading
	// the count BEFORE adding caused a time-of-check/time-of-use race: two
	// near-simultaneous joins both saw 0 and neither reached the 2-player
	// start threshold. SADD returns whether the member was newly added.
	added, err := m.Redis.SAdd(ctx, key, userID).Result()
	if err != nil {
		return err
	}

	newCount, err := m.Redis.SCard(ctx, key).Result()
	if err != nil {
		return err
	}

	// Enforce capacity using the post-add count. If this player pushed the
	// room over its max, roll back the add and reject.
	if int(newCount) > room.MaxPlayers {
		m.Redis.SRem(ctx, key, userID)
		return fmt.Errorf("room is full")
	}

	// Check if we have enough players to start the game
	if added == 1 {
		fmt.Printf("[ROOM %d] Player %d joined → %d players total\n", roomID, userID, newCount)
	}

	if newCount >= 2 && room.Status == "waiting" {
		// Check if game is not already starting
		startingKey := fmt.Sprintf("room:%d:starting", roomID)
		isStarting, _ := m.Redis.Exists(ctx, startingKey).Result()

		if isStarting == 0 {
			// Mark as starting to prevent duplicate starts (5 seconds)
			m.Redis.SetEx(ctx, startingKey, "1", 5*time.Second)

			fmt.Printf("[ROOM %d] %d players → starting game in 3s\n", roomID, newCount)

			// Start countdown in goroutine
			go m.StartGameCountdown(roomID)
		}
	}

	// Player membership changed; drop the cached snapshot so any derived
	// reads repopulate from the source of truth.
	m.invalidateRoomCache(ctx, roomID)

	return nil
}

func (m *Manager) LeaveRoom(roomID, userID uint) error {
	ctx := context.Background()
	key := fmt.Sprintf("room:%d:players", roomID)
	if err := m.Redis.SRem(ctx, key, userID).Err(); err != nil {
		return err
	}
	// Player membership changed; invalidate the cached room snapshot.
	m.invalidateRoomCache(ctx, roomID)
	return nil
}

func (m *Manager) GetRoomPlayers(roomID uint) ([]uint, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if game := m.games[roomID]; game != nil {
		players := make([]uint, len(game.Players))
		for i, p := range game.Players {
			players[i] = p.ID
		}
		return players, nil
	}
	return m.waitingPlayers(roomID)
}

func (m *Manager) waitingPlayers(roomID uint) ([]uint, error) {
	ctx := context.Background()
	key := fmt.Sprintf("room:%d:players", roomID)

	members, err := m.Redis.SMembers(ctx, key).Result()
	if err != nil {
		return nil, err
	}

	var playerIDs []uint
	for _, member := range members {
		var id uint
		fmt.Sscanf(member, "%d", &id)
		playerIDs = append(playerIDs, id)
	}

	return playerIDs, nil
}

func (m *Manager) StartGameCountdown(roomID uint) {
	ctx := context.Background()

	// Countdown: 3, 2, 1
	for i := 3; i > 0; i-- {
		countdownData, _ := json.Marshal(map[string]interface{}{
			"type":      "gameStarting",
			"room_id":   fmt.Sprintf("%d", roomID), // String for WebSocket hub
			"countdown": i,
			"message":   fmt.Sprintf("Game starting in %d...", i),
		})
		m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), countdownData)
		fmt.Printf("[ROOM %d] Countdown: %d\n", roomID, i)

		time.Sleep(1 * time.Second)
	}

	// Start the game
	fmt.Printf("[ROOM %d] Starting game NOW!\n", roomID)
	room, err := m.StartGame(roomID)
	if err != nil {
		fmt.Printf("[ROOM %d] Failed to start game: %v\n", roomID, err)
		// Broadcast error
		errorData, _ := json.Marshal(map[string]interface{}{
			"type":    "error",
			"room_id": fmt.Sprintf("%d", roomID),
			"message": fmt.Sprintf("Failed to start game: %v", err),
		})
		m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), errorData)
	} else {
		fmt.Printf("[ROOM %d] Game started successfully! Status: %s\n", roomID, room.Status)
	}
}

func (m *Manager) StartGame(roomID uint) (*models.Room, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	room, err := m.GetRoom(roomID)
	if err != nil {
		return nil, err
	}

	playerIDs, err := m.waitingPlayers(roomID)
	if err != nil {
		return nil, err
	}

	if len(playerIDs) < 2 {
		return nil, fmt.Errorf("need at least 2 players to start game")
	}

	if room.Status != "waiting" || m.games[roomID] != nil {
		return nil, errors.New("room is not waiting")
	}
	// shortcut: live hands belong to one server; use durable seat reservations before adding replicas.
	for _, hand := range m.games {
		for _, id := range playerIDs {
			if hand.GetPlayer(id) != nil {
				return nil, fmt.Errorf("player %d already has an active hand", id)
			}
		}
	}
	var users []models.User
	if err := m.DB.Where("id IN ?", playerIDs).Find(&users).Error; err != nil {
		return nil, err
	}

	// Convert to poker players
	players := make([]*poker.Player, len(users))
	for i, user := range users {
		players[i] = &poker.Player{
			ID:       user.ID,
			Username: user.Username,
			Chips:    user.Chips,
			Position: i,
			Active:   true,
		}
	}

	game := poker.NewGame(roomID, players, room.SmallBlind, room.BigBlind)
	if err := game.Start(); err != nil {
		return nil, err
	}

	snapshot, err := game.Checkpoint()
	if err != nil {
		return nil, err
	}
	dbGame := &models.Game{RoomID: roomID, Status: "active", Pot: game.Pots[0].Amount, Stage: string(game.Phase), Snapshot: snapshot}
	if err := m.DB.Transaction(func(tx *gorm.DB) error {
		if err := updateOne(tx.Model(room).Where("status = ?", "waiting").Update("status", "playing")); err != nil {
			return err
		}
		return tx.Create(dbGame).Error
	}); err != nil {
		return nil, err
	}
	game.ID = dbGame.ID
	m.games[roomID] = game
	room.Status = "playing"
	ctx := context.Background()
	m.invalidateRoomCache(ctx, roomID)

	roomIDStr := fmt.Sprintf("%d", roomID)

	// 1. Send hole cards to each player privately
	for _, player := range game.Players {
		dealData, _ := json.Marshal(map[string]interface{}{
			"type":            "deal",
			"room_id":         roomIDStr,
			"phase":           game.Phase,
			"community_cards": game.CommunityCards,
			"player_id":       player.ID,
			"hole_cards":      player.HoleCards,
		})
		m.Redis.Publish(ctx, fmt.Sprintf("deal:%d:%d", roomID, player.ID), dealData)
		fmt.Printf("[ROOM %d] Sent deal to player %d with %d cards\n", roomID, player.ID, len(player.HoleCards))
	}

	// 2. Broadcast phase change
	phaseData, _ := json.Marshal(map[string]interface{}{
		"type":    "phaseChange",
		"room_id": roomIDStr,
		"phase":   game.Phase,
	})
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), phaseData)
	fmt.Printf("[ROOM %d] Broadcast: phaseChange (phase=%s)\n", roomID, game.Phase)

	// 3. Broadcast pot update
	potData, _ := json.Marshal(map[string]interface{}{
		"type":        "potUpdate",
		"room_id":     roomIDStr,
		"pot":         game.Pots[0].Amount,
		"current_bet": game.CurrentBet,
	})
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), potData)
	fmt.Printf("[ROOM %d] Broadcast: potUpdate (pot=%d, current_bet=%d)\n", roomID, game.Pots[0].Amount, game.CurrentBet)

	if game.Phase == poker.PhaseShowdown {
		if err := m.finishGame(game, nil); err != nil {
			return nil, err
		}
		room.Status = "finished"
		return room, nil
	}

	// 4. Broadcast player turn
	currentPlayer := game.Players[game.CurrentPosition]
	turnData, _ := json.Marshal(map[string]interface{}{
		"type":      "playerTurn",
		"room_id":   roomIDStr,
		"player_id": currentPlayer.ID,
		"username":  currentPlayer.Username,
		"position":  game.CurrentPosition,
	})
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), turnData)
	fmt.Printf("[ROOM %d] Broadcast: playerTurn (player=%s, position=%d)\n", roomID, currentPlayer.Username, game.CurrentPosition)

	// 5. Broadcast full game state
	gameStateData, _ := json.Marshal(map[string]interface{}{
		"type":    "gameState",
		"room_id": roomIDStr,
		"game":    anticheat.GetPartialGameState(game, 0),
	})
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), gameStateData)
	fmt.Printf("[ROOM %d] Broadcast: gameState\n", roomID)

	return room, nil
}

func (m *Manager) ProcessAction(roomID, playerID uint, action string, amount int64) error {
	_, err := m.ApplyAction(roomID, playerID, action, amount, nil)
	return err
}

// validate runs under the hand lock, before any chips or cards change.
func (m *Manager) ApplyAction(roomID, playerID uint, action string, amount int64, validate func(*poker.Game) error) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	game := m.games[roomID]
	if game == nil {
		return nil, fmt.Errorf("game not found for room %d", roomID)
	}
	if validate != nil {
		if err := validate(game); err != nil {
			return nil, err
		}
	}
	next := game.Clone()
	if err := next.ProcessAction(playerID, poker.Action(action), amount); err != nil {
		return nil, err
	}
	snapshot, err := next.Checkpoint()
	if err != nil {
		return nil, err
	}
	if err := updateOne(m.DB.Model(&models.Game{}).Where("id = ? AND status = ?", next.ID, "active").Updates(map[string]interface{}{
		"snapshot": snapshot, "stage": string(next.Phase), "pot": next.Pots[0].Amount,
	})); err != nil {
		return nil, err
	}
	*game = *next

	ctx := context.Background()
	roomIDStr := fmt.Sprintf("%d", roomID)

	// 1. Publish action event
	actionData, _ := json.Marshal(map[string]interface{}{
		"type":      "player_action",
		"room_id":   roomIDStr,
		"player_id": playerID,
		"action":    action,
		"amount":    amount,
		"game":      anticheat.GetPartialGameState(game, 0),
	})
	state := anticheat.GetPartialGameState(game, playerID)
	if game.Phase == poker.PhaseShowdown || game.Phase == poker.PhaseFinished {
		return state, m.finishGame(game, actionData)
	}
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), actionData)

	// 3. Broadcast whose turn it is next (if game is still active)
	currentPlayer := game.Players[game.CurrentPosition]
	turnData, _ := json.Marshal(map[string]interface{}{
		"type":      "playerTurn",
		"room_id":   roomIDStr,
		"player_id": currentPlayer.ID,
		"username":  currentPlayer.Username,
		"position":  game.CurrentPosition,
	})
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), turnData)
	fmt.Printf("[ROOM %d] Turn switched to player %s (ID: %d, position: %d)\n", roomID, currentPlayer.Username, currentPlayer.ID, game.CurrentPosition)

	return state, nil
}

func updateOne(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// Caller holds mu. An unfinished, cancelled hand never debited the stored balances.
func (m *Manager) finishGame(game *poker.Game, actionData []byte) error {
	completed := game.Phase == poker.PhaseFinished || game.Phase == poker.PhaseShowdown
	status := "cancelled"
	if completed {
		status = "finished"
	}
	err := m.DB.Transaction(func(tx *gorm.DB) error {
		if err := updateOne(tx.Model(&models.Game{}).Where("id = ? AND status = ?", game.ID, "active").Updates(map[string]interface{}{"status": status, "stage": string(poker.PhaseFinished), "snapshot": nil})); err != nil {
			return err
		}
		if completed {
			for _, p := range game.Players {
				if err := updateOne(tx.Model(&models.User{}).Where("id = ?", p.ID).Update("chips", p.Chips)); err != nil {
					return err
				}
			}
		}
		return updateOne(tx.Model(&models.Room{}).Where("id = ?", game.RoomID).Update("status", "finished"))
	})
	if err != nil {
		return err
	}
	ctx := context.Background()
	roomID := fmt.Sprint(game.RoomID)
	channel := "room:" + roomID
	m.invalidateRoomCache(ctx, game.RoomID)
	if actionData != nil {
		m.Redis.Publish(ctx, channel, actionData)
	}
	if game.Phase == poker.PhaseShowdown {
		data, _ := json.Marshal(map[string]interface{}{"type": "showdown", "room_id": roomID, "community_cards": game.CommunityCards, "players": m.serializePlayersForShowdown(game)})
		m.Redis.Publish(ctx, channel, data)
	}
	end, _ := json.Marshal(map[string]interface{}{"type": "game_end", "room_id": roomID, "winners": m.getWinners(game)})
	m.Redis.Publish(ctx, channel, end)
	delete(m.games, game.RoomID)
	return nil
}

func (m *Manager) serializePlayersForShowdown(game *poker.Game) []map[string]interface{} {
	players := make([]map[string]interface{}, len(game.Players))
	for i, p := range game.Players {
		player := map[string]interface{}{
			"id":       p.ID,
			"username": p.Username,
			"chips":    p.Chips,
			"bet":      p.Bet,
			"position": p.Position,
			"folded":   p.Folded,
			"all_in":   p.AllIn,
		}

		// Add hand evaluation for non-folded players
		if !p.Folded {
			player["hole_cards"] = p.HoleCards
			allCards := append(p.HoleCards, game.CommunityCards...)
			hand := poker.EvaluateHand(allCards)
			player["hand"] = hand.Rank.String()
			player["best_five"] = hand.BestFive
		}

		players[i] = player
	}
	return players
}

// getWinners returns the authoritative winner information recorded by the
// poker engine (Showdown / AwardToLastPlayer). It no longer recomputes winners
// or pot splits independently — doing so previously risked diverging from the
// chip amounts actually credited to players (e.g. with side pots or split
// pots). The engine is the single source of truth.
func (m *Manager) getWinners(game *poker.Game) []map[string]interface{} {
	winners := make([]map[string]interface{}, 0, len(game.Winners))

	for _, w := range game.Winners {
		entry := map[string]interface{}{
			"player_id": w.PlayerID,
			"username":  w.Username,
			"amount":    w.Amount,
		}
		// HandRank/BestFive are empty for a win by fold; include them only
		// when a showdown actually evaluated a hand.
		if w.HandRank != "" {
			entry["hand"] = w.HandRank
			entry["cards"] = w.BestFive
		}
		winners = append(winners, entry)
	}

	return winners
}

// ---------------------------------------------------------------------------
// Admin support methods
// ---------------------------------------------------------------------------

// LiveGameInfo is a lightweight snapshot of an in-progress game for admin views.
type LiveGameInfo struct {
	RoomID      uint   `json:"room_id"`
	GameID      uint   `json:"game_id"`
	Phase       string `json:"phase"`
	PlayerCount int    `json:"player_count"`
	Pot         int64  `json:"pot"`
	CurrentBet  int64  `json:"current_bet"`
}

// ListLiveGames returns a snapshot of all in-memory games currently in progress.
// It takes the read lock so it is safe to call concurrently with gameplay.
func (m *Manager) ListLiveGames() []LiveGameInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]LiveGameInfo, 0, len(m.games))
	for roomID, g := range m.games {
		var pot int64
		for _, p := range g.Pots { pot += p.Amount }
		out = append(out, LiveGameInfo{
			RoomID:      roomID,
			GameID:      g.ID,
			Phase:       string(g.Phase),
			PlayerCount: len(g.Players),
			Pot:         pot,
			CurrentBet:  g.CurrentBet,
		})
	}
	return out
}

// LiveGameCount returns the number of games currently in progress.
func (m *Manager) LiveGameCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.games)
}

// GameState returns a sanitized full game-state snapshot for a room, or an
// error if no live game exists. Hole cards are hidden (forPlayerID = 0).
func (m *Manager) GameState(roomID uint) (map[string]interface{}, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	game, ok := m.games[roomID]
	if !ok {
		return nil, fmt.Errorf("no active game for room %d", roomID)
	}
	return anticheat.GetPartialGameState(game, 0), nil
}

// ForceEndGame ends the in-progress game in a room immediately (admin action).
// A terminal hand retained after a storage failure is settled, not cancelled.
func (m *Manager) ForceEndGame(roomID uint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	game := m.games[roomID]
	if game == nil {
		return fmt.Errorf("no active game for room %d", roomID)
	}
	return m.finishGame(game, nil)
}

// Active seats are part of the hand checkpoint, not the waiting list.
func (m *Manager) KickPlayer(roomID, userID uint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.games[roomID] != nil {
		return errors.New("end the active hand before removing a seat")
	}
	ctx := context.Background()
	key := fmt.Sprintf("room:%d:players", roomID)
	removed, err := m.Redis.SRem(ctx, key, userID).Result()
	if err != nil {
		return err
	}
	if removed == 0 {
		return fmt.Errorf("player %d is not in room %d", userID, roomID)
	}
	m.invalidateRoomCache(ctx, roomID)

	kickData, _ := json.Marshal(map[string]interface{}{
		"type":      "player_kicked",
		"room_id":   fmt.Sprintf("%d", roomID),
		"player_id": userID,
	})
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), kickData)
	return nil
}

// CloseRoom force-closes a room: ends any live game, marks the room finished,
// clears its membership set, and clears caches. Soft-deletes the DB row.
func (m *Manager) CloseRoom(roomID uint) error {
	ctx := context.Background()

	// End any in-progress game first so chips settle.
	m.mu.Lock()
	defer m.mu.Unlock()
	if game := m.games[roomID]; game != nil {
		if err := m.finishGame(game, nil); err != nil {
			return err
		}
	}

	// Mark finished and clear membership + caches.
	if err := m.DB.Model(&models.Room{}).Where("id = ?", roomID).Update("status", "finished").Error; err != nil {
		return err
	}
	m.Redis.Del(ctx, fmt.Sprintf("room:%d:players", roomID))
	m.Redis.Del(ctx, fmt.Sprintf("room:%d:starting", roomID))
	m.invalidateRoomCache(ctx, roomID)

	closeData, _ := json.Marshal(map[string]interface{}{
		"type":    "room_closed",
		"room_id": fmt.Sprintf("%d", roomID),
	})
	m.Redis.Publish(ctx, fmt.Sprintf("room:%d", roomID), closeData)

	// Soft-delete the room row.
	return m.DB.Delete(&models.Room{}, roomID).Error
}
