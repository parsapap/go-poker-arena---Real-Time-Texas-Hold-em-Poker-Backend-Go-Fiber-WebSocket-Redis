package websocket

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/redis/go-redis/v9"
	"log"
)

type Hub struct {
	Clients    map[*Client]bool
	Rooms      map[string]map[*Client]bool
	Broadcast  chan *Message
	Register   chan *Client
	Unregister chan *Client
	Redis      *redis.Client
}

func NewHub(redisClient *redis.Client) *Hub {
	return &Hub{
		Clients:    make(map[*Client]bool),
		Rooms:      make(map[string]map[*Client]bool),
		Broadcast:  make(chan *Message, 256),
		Register:   make(chan *Client),
		Unregister: make(chan *Client),
		Redis:      redisClient,
	}
}

func (h *Hub) Run() {
	h.RunContext(context.Background())
}

// RunContext runs the hub event loop until ctx is cancelled, at which point it
// tears down its Redis subscription and returns so the process can shut down
// cleanly.
func (h *Hub) RunContext(ctx context.Context) {
	pubsub := h.Redis.PSubscribe(ctx, "room:*", "deal:*:*")
	defer pubsub.Close()
	events := pubsub.Channel()

	for {
		select {
		case <-ctx.Done():
			log.Printf("[HUB] Shutting down hub event loop")
			return

		case event, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			h.routeEvent(event)

		case client := <-h.Register:
			h.Clients[client] = true
			if client.RoomID != "" {
				if h.Rooms[client.RoomID] == nil {
					h.Rooms[client.RoomID] = make(map[*Client]bool)
				}
				h.Rooms[client.RoomID][client] = true
				log.Printf("Client %s joined room %s", client.Username, client.RoomID)
			}

		case client := <-h.Unregister:
			if _, ok := h.Clients[client]; ok {
				delete(h.Clients, client)
				if client.RoomID != "" {
					if room, ok := h.Rooms[client.RoomID]; ok {
						delete(room, client)
						if len(room) == 0 {
							delete(h.Rooms, client.RoomID)
						}
					}
				}
				close(client.Send)
				log.Printf("Client %s disconnected", client.Username)
			}

		case message := <-h.Broadcast:
			// Only broadcast locally - Redis pub/sub is for multi-server scaling
			// Using both causes duplicate messages
			h.deliver(message, 0)
		}
	}
}

func (h *Hub) routeEvent(event *redis.Message) {
	var message Message
	if err := json.Unmarshal([]byte(event.Payload), &message); err != nil {
		log.Printf("error unmarshaling redis message: %v", err)
		return
	}
	if message.Type == "joined" || message.Type == "deal" && message.PlayerID != 0 {
		if message.PlayerID != 0 && event.Channel == fmt.Sprintf("deal:%s:%d", message.RoomID, message.PlayerID) {
			h.deliver(&message, message.PlayerID)
		}
		return
	}
	if event.Channel == "room:"+message.RoomID && message.HoleCards == nil {
		h.deliver(&message, 0)
	}
}

func (h *Hub) deliver(message *Message, recipient uint) {
	if message.RoomID == "" {
		return
	}

	data, err := json.Marshal(message)
	if err != nil {
		log.Printf("error marshaling message: %v", err)
		return
	}

	if room, ok := h.Rooms[message.RoomID]; ok {
		for client := range room {
			if recipient != 0 && client.UserID != recipient {
				continue
			}
			select {
			case client.Send <- data:
			default:
				// ReadPump can still send replies. Only Unregister closes Send.
				client.Conn.Close()
				delete(room, client)
			}
		}
	}
}
