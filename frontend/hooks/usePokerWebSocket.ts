import { useEffect, useRef, useState } from 'react'
import { useGameStore } from '@/store/gameStore'
import { getWebSocketUrl } from '@/lib/websocketUtils'
import { cardsToStrings, type BackendCard } from '@/lib/cardUtils'
import type { GamePhase, Player as ServerPlayer, Pot, WebSocketMessage } from '@/types/websocket'
import { logger } from '@/lib/logger'

interface TableState {
  players: ServerPlayer[]
  community_cards?: BackendCard[]
  pots: Pot[]
  current_bet?: number
  phase: GamePhase
  current_position: number
}

interface UsePokerWebSocketProps {
  roomId: string
  userId: number
  username: string
  enabled?: boolean
  onConnect?: () => void
  onDisconnect?: () => void
  onError?: (error: Event) => void
}

export function usePokerWebSocket({
  roomId,
  userId,
  username,
  enabled = true,
  onConnect,
  onDisconnect,
  onError
}: UsePokerWebSocketProps) {
  const [isConnected, setIsConnected] = useState(false)
  const [isReconnecting, setIsReconnecting] = useState(false)
  
  const wsRef = useRef<WebSocket | null>(null)
  const retryRef = useRef<(() => void) | null>(null)

  // Use ref for userId to avoid stale closure issues
  const userIdRef = useRef(userId)
  userIdRef.current = userId

  useEffect(() => {
    if (!enabled || !userId || !username || !roomId) return

    const game = useGameStore.getState()
    game.resetGame()
    game.setRoomId(roomId)

    let socket: WebSocket | null = null
    let stopped = false
    let joined = false
    let rejected = false
    let attempts = 0
    let heartbeat: ReturnType<typeof setInterval> | undefined
    let retry: ReturnType<typeof setTimeout> | undefined
    let joinDeadline: ReturnType<typeof setTimeout> | undefined

    const setPlayers = (players: ServerPlayer[]) => {
      useGameStore.getState().setPlayers(players.map((p) => ({ ...p, isFolded: p.folded ?? false, isActive: !p.folded })))
    }

    const handleMessage = (data: string) => {
      let msg: WebSocketMessage
      try {
        msg = JSON.parse(data)
      } catch {
        return
      }

      const store = useGameStore.getState()

      switch (msg.type) {
        case 'ping':
          logger.info('Received ping from server')
          if (wsRef.current?.readyState === WebSocket.OPEN) {
            wsRef.current.send(JSON.stringify({ type: 'pong' }))
            logger.info('Sent pong response')
          } else {
            logger.warn('Cannot send pong - socket not open')
          }
          break
        case 'pong':
          logger.info('Received pong from server')
          break
        case 'playerJoined':
          store.addChatMessage({ user: 'System', message: `👋 ${msg.username || 'Player'} joined`, timestamp: Date.now() })
          break
        case 'joined':
        case 'gameState': {
          const isJoin = msg.type === 'joined'
          if (isJoin && joined) break
          const state = (msg as WebSocketMessage & { game?: TableState }).game
          if (state) {
            const { players, community_cards, pots, current_bet, phase, current_position } = state
            if (isJoin) {
              const own = players.find(p => p.id === userIdRef.current)
              store.setHoleCards(cardsToStrings(own?.hole_cards ?? []))
            }
            setPlayers(players)
            store.setCommunityCards(cardsToStrings(community_cards ?? []))
            store.setPot(pots.reduce((sum, p) => sum + p.amount, 0))
            store.setCurrentBet(current_bet ?? 0)
            store.setPhase(phase)
            store.setMyTurn(phase !== 'showdown' && phase !== 'finished' && players[current_position]?.id === userIdRef.current)
          }
          if (isJoin) {
            clearTimeout(joinDeadline)
            joined = true
            attempts = 0
            setIsConnected(true)
            setIsReconnecting(false)
            onConnect?.()
          }
          break
        }
        case 'deal':
          const dealData = msg.payload || msg.data || msg
          if (dealData) {
            const { holeCards, hole_cards, playerId, player_id, communityCards, community_cards, phase } = dealData as any
            const dealPlayerId = playerId || player_id
            const dealHoleCards = holeCards || hole_cards
            const currentUserId = userIdRef.current
            if (Number(dealPlayerId) === currentUserId && dealHoleCards?.length) {
              store.setHoleCards(cardsToStrings(dealHoleCards as BackendCard[]))
            }
            const cards = communityCards || community_cards
            if (cards) store.setCommunityCards(cardsToStrings(cards as BackendCard[]))
            if (phase) store.setPhase(phase)
          }
          break
        case 'player_action':
        case 'playerAction':
          // Data can be in payload or at root level
          const actionData = msg.payload || msg
          const actionPlayerId = (actionData as any).playerId || (actionData as any).player_id || (msg as any).player_id
          const actionType = (actionData as any).action || (msg as any).action
          const actionAmount = (actionData as any).amount || (msg as any).amount || 0
          const actionGame = (actionData as any).game || (msg as any).game
          
          // Get username from game players or message
          let actionUsername = msg.username
          if (!actionUsername && actionGame?.players) {
            const player = actionGame.players.find((p: any) => p.id === actionPlayerId)
            actionUsername = player?.username
          }
          
          // Update game state from the game object
          if (actionGame) {
            const { pots, current_bet, current_position, players, community_cards, phase }: TableState = actionGame
            store.setPot(pots.reduce((sum, p) => sum + p.amount, 0))
            if (current_bet !== undefined) store.setCurrentBet(current_bet)
            // Update community cards if phase changed
            if (community_cards && community_cards.length > 0) {
              store.setCommunityCards(cardsToStrings(community_cards as BackendCard[]))
            }
            if (phase) store.setPhase(phase)
            // Update whose turn it is
            if (players) {
              setPlayers(players)
              store.setMyTurn(phase !== 'finished' && phase !== 'showdown' && players[current_position]?.id === userIdRef.current)
            }
          }
          
          if (actionType) {
            store.addChatMessage({ user: actionUsername || 'Player', message: `${actionType}${actionAmount ? ` $${actionAmount}` : ''}`, timestamp: Date.now() })
          }
          break
        case 'phaseChange':
        case 'phase_change':
          // Phase data can be in payload or at root level
          const phaseData = msg.payload || msg.data || msg
          if (phaseData) {
            const phase = (phaseData as any).phase || (msg as any).phase
            if (phase) store.setPhase(phase)
            const { communityCards, community_cards, pot, pots } = phaseData as any
            const cards = communityCards || community_cards
            if (cards) store.setCommunityCards(cardsToStrings(cards as BackendCard[]))
            const potVal = pots?.reduce((s: number, p: any) => s + (p.amount || 0), 0) ?? pot
            if (potVal !== undefined) store.setPot(potVal)
          }
          break
        case 'winner':
          if (msg.payload) {
            const { winnerId, winnerName, amount, hand } = msg.payload
            store.setWinner({ id: winnerId, name: winnerName, amount, hand })
            store.addChatMessage({ user: 'System', message: `🏆 ${winnerName} wins ${amount}!`, timestamp: Date.now() })
          }
          break
        case 'turn':
          if (msg.payload) store.setMyTurn(msg.payload.playerId === userIdRef.current)
          break
        case 'chat':
          if (msg.payload) store.addChatMessage({ user: msg.username || 'Anon', message: msg.payload.message, timestamp: Date.now() })
          break
        case 'error':
          const errorMsg = msg.payload?.message || msg.data?.message || (msg as any).message || 'Error'
          if (msg.data?.join_failed) {
            rejected = true
            socket?.close(1000)
            setIsReconnecting(false)
          }
          store.addChatMessage({ user: 'System', message: `⚠️ ${errorMsg}`, timestamp: Date.now() })
          break
        case 'gameStarting':
          // countdown can be at root level or in data/payload
          logger.info('gameStarting message:', JSON.stringify(msg))
          const countdown = (msg as any).countdown || msg.data?.countdown || msg.payload?.countdown
          store.addChatMessage({ user: 'System', message: `🎮 Game starting in ${countdown}...`, timestamp: Date.now() })
          break
        case 'potUpdate':
          const potUpdateData = msg.payload || msg.data || msg
          if (potUpdateData) {
            const { pot, current_bet, currentBet } = potUpdateData as any
            if (pot !== undefined) store.setPot(pot)
            if (current_bet !== undefined || currentBet !== undefined) store.setCurrentBet(current_bet || currentBet)
          }
          break
        case 'playerTurn':
          const turnData = msg.payload || msg.data || msg
          if (turnData) {
            const turnPlayerId = (turnData as any).player_id || (turnData as any).playerId
            const currentUserId = userIdRef.current
            logger.info(`playerTurn: player_id=${turnPlayerId}, userId=${currentUserId}, isMyTurn=${turnPlayerId === currentUserId}`)
            store.setMyTurn(turnPlayerId === currentUserId)
          }
          break
        case 'showdown':
          // Showdown data can be at root level or in payload
          const showdownData = msg.payload || msg.data || msg
          console.log('[SHOWDOWN] Raw message:', JSON.stringify(msg))
          if (showdownData) {
            const players = (showdownData as any).players
            const communityCards = (showdownData as any).community_cards
            if (players) {
              setPlayers(players)
              console.log('[SHOWDOWN] Updated players with hole cards')
            }
            if (communityCards) {
              store.setCommunityCards(cardsToStrings(communityCards as BackendCard[]))
            }
            store.setPhase('showdown')
          }
          break
        case 'game_end':
          // Handle game end with winners array
          const gameEndData = msg.payload || msg.data || msg
          const winners = (gameEndData as any).winners
          store.setMyTurn(false)
          store.setPhase('finished')
          if (winners?.length) {
            const winner = winners[0]
            store.setWinner({ id: winner.player_id, name: winner.username, amount: winner.amount, hand: winner.hand ?? '' })
            store.addChatMessage({
              user: 'System',
              message: `${winner.username} wins $${winner.amount}${winner.hand ? ` with ${winner.hand}` : ''}!`,
              timestamp: Date.now()
            })
          }
          break
      }
    }

    const connect = () => {
      if (stopped || socket) return
      const token = localStorage.getItem('token')
      const conn = new WebSocket(`${getWebSocketUrl()}/ws?token=${encodeURIComponent(token || '')}&room_id=${encodeURIComponent(roomId)}`)
      socket = wsRef.current = conn
      joinDeadline = setTimeout(() => conn.close(), 10000)
      conn.onopen = () => {
        conn.send(JSON.stringify({ type: 'join' }))
        heartbeat = setInterval(() => {
          if (conn.readyState === WebSocket.OPEN) conn.send(JSON.stringify({ type: 'ping' }))
        }, 25000)
      }
      conn.onmessage = (e) => {
        if (!stopped) handleMessage(e.data)
      }
      conn.onerror = (e) => onError?.(e)
      conn.onclose = () => {
        clearInterval(heartbeat)
        clearTimeout(joinDeadline)
        if (stopped) return
        socket = wsRef.current = null
        if (joined) onDisconnect?.()
        joined = false
        setIsConnected(false)
        useGameStore.getState().setMyTurn(false)
        if (rejected) return
        setIsReconnecting(true)
        if (attempts < 5) retry = setTimeout(connect, Math.min(1000 * 2 ** attempts++, 10000))
      }
    }

    retryRef.current = () => {
      clearTimeout(retry)
      attempts = 0
      connect()
    }
    connect()
    return () => {
      stopped = true
      clearTimeout(retry)
      clearTimeout(joinDeadline)
      clearInterval(heartbeat)
      socket?.close(1000)
      wsRef.current = null
      retryRef.current = null
      setIsConnected(false)
      setIsReconnecting(false)
    }
  }, [enabled, userId, username, roomId]) // Connection callbacks do not change the socket identity.

  const sendAction = (action: string, amount?: number) => {
    if (isConnected && wsRef.current?.readyState === WebSocket.OPEN) {
      wsRef.current.send(JSON.stringify({
        type: 'action',
        room_id: roomId,
        user_id: userId,
        payload: { action, amount: amount || 0 }
      }))
    }
  }

  const sendChat = (message: string) => {
    if (isConnected && wsRef.current?.readyState === WebSocket.OPEN) {
      wsRef.current.send(JSON.stringify({
        type: 'chat',
        room_id: roomId,
        user_id: userId,
        username,
        payload: { message }
      }))
    }
  }

  return {
    isConnected,
    isReconnecting,
    sendAction,
    sendChat,
    reconnect: () => retryRef.current?.()
  }
}
