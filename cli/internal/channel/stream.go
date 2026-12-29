package channel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/control"
	"github.com/gorilla/websocket"
)

const (
	closeTokenExpired  = 4401
	closeByteLimit     = 4402
	closeFrameTooLarge = 4409
)

type streamPeer struct {
	id      string
	role    string
	exp     int64
	ws      *websocket.Conn
	writeMu sync.Mutex
	closed  bool
}

func (p *streamPeer) sendText(msg []byte) bool {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed {
		return false
	}
	_ = p.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return p.ws.WriteMessage(websocket.TextMessage, msg) == nil
}

func (p *streamPeer) sendBinary(msg []byte) bool {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed {
		return false
	}
	_ = p.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return p.ws.WriteMessage(websocket.BinaryMessage, msg) == nil
}

func (p *streamPeer) closeWith(code int, reason string) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	_ = p.ws.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason),
		time.Now().Add(2*time.Second),
	)
	_ = p.ws.Close()
}

type streamRoom struct {
	peers          map[*streamPeer]bool
	reserved       int
	maxPeers       int
	maxBytes       *int64
	bytesForwarded int64
}

func streamRoomKey(instanceID, streamID string) string {
	return instanceID + ":" + streamID
}

func (h *Hub) reserveStream(instanceID, streamID string, maxPeers int, maxBytes *int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streams == nil {
		h.streams = map[string]*streamRoom{}
	}
	key := streamRoomKey(instanceID, streamID)
	r := h.streams[key]
	active := 0
	if r != nil {
		active = len(r.peers) + r.reserved
	}

	effectiveMaxPeers := maxPeers
	if active > 0 && r.maxPeers > 0 && r.maxPeers < effectiveMaxPeers {
		effectiveMaxPeers = r.maxPeers
	}
	if active >= effectiveMaxPeers {
		return common.NewError(
			http.StatusConflict,
			fmt.Sprintf("stream is full (max %d peers)", effectiveMaxPeers),
			"RESOURCE_EXHAUSTED",
		)
	}

	var effectiveMaxBytes *int64
	if active > 0 && r.maxBytes != nil && maxBytes != nil {
		v := *r.maxBytes
		if *maxBytes < v {
			v = *maxBytes
		}
		effectiveMaxBytes = &v
	} else if active > 0 && r.maxBytes != nil {
		v := *r.maxBytes
		effectiveMaxBytes = &v
	} else if maxBytes != nil {
		v := *maxBytes
		effectiveMaxBytes = &v
	}

	if r != nil && effectiveMaxBytes != nil && r.bytesForwarded >= *effectiveMaxBytes {
		return common.NewError(http.StatusConflict, "stream byte limit exceeded", "RESOURCE_EXHAUSTED")
	}

	if r == nil {
		r = &streamRoom{peers: map[*streamPeer]bool{}}
		h.streams[key] = r
	}
	r.maxPeers = effectiveMaxPeers
	r.maxBytes = effectiveMaxBytes
	r.reserved++
	return nil
}

func (h *Hub) cancelStreamReserve(instanceID, streamID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := streamRoomKey(instanceID, streamID)
	r := h.streams[key]
	if r == nil {
		return
	}
	if r.reserved > 0 {
		r.reserved--
	}
	if len(r.peers) == 0 && r.reserved == 0 {
		delete(h.streams, key)
	}
}

func (h *Hub) attachStreamPeer(instanceID, streamID string, p *streamPeer) (existing []*streamPeer, peerCount int, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := streamRoomKey(instanceID, streamID)
	r := h.streams[key]
	if r == nil {
		return nil, 0, false
	}
	if r.reserved > 0 {
		r.reserved--
	}
	existing = make([]*streamPeer, 0, len(r.peers))
	for other := range r.peers {
		existing = append(existing, other)
	}
	r.peers[p] = true
	return existing, len(r.peers), true
}

func (h *Hub) leaveStreamPeer(instanceID, streamID string, p *streamPeer) (remaining []*streamPeer, removed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := streamRoomKey(instanceID, streamID)
	r := h.streams[key]
	if r == nil || !r.peers[p] {
		return nil, false
	}
	delete(r.peers, p)
	if len(r.peers) == 0 && r.reserved == 0 {
		delete(h.streams, key)
		return nil, true
	}
	remaining = make([]*streamPeer, 0, len(r.peers))
	for other := range r.peers {
		remaining = append(remaining, other)
	}
	return remaining, true
}

func (h *Hub) relayStreamBinary(instanceID, streamID string, sender *streamPeer, payload []byte) {
	h.mu.Lock()
	key := streamRoomKey(instanceID, streamID)
	r := h.streams[key]
	if r == nil || !r.peers[sender] {
		h.mu.Unlock()
		return
	}
	recipients := make([]*streamPeer, 0, len(r.peers)-1)
	for other := range r.peers {
		if other != sender {
			recipients = append(recipients, other)
		}
	}
	wouldForward := int64(len(payload)) * int64(len(recipients))
	if r.maxBytes != nil && r.bytesForwarded+wouldForward > *r.maxBytes {
		allPeers := make([]*streamPeer, 0, len(r.peers))
		for other := range r.peers {
			allPeers = append(allPeers, other)
		}
		delete(h.streams, key)
		h.mu.Unlock()
		for _, p := range allPeers {
			p.closeWith(closeByteLimit, "byte limit exceeded")
		}
		return
	}
	r.bytesForwarded += wouldForward
	h.mu.Unlock()

	for _, rec := range recipients {
		rec.sendBinary(payload)
	}
}

// --- POST /streams -------------------------------------------------------

func (h *Handler) createStream(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("instance")
	id, user, err := h.Ident.ResolveRequest(r, h.Auth)
	if err != nil {
		return err
	}
	if user != nil {
		return common.PermissionDenied("stream minting requires an org API key")
	}
	if err := auth.Require(id, "channel", name, auth.Write); err != nil {
		return err
	}
	inst := h.Reg.GetOrCreate("channel", name)

	var body struct {
		StreamID   any `json:"stream_id"`
		TTLSeconds any `json:"ttl_seconds"`
		MaxPeers   any `json:"max_peers"`
		MaxBytes   any `json:"max_bytes"`
	}
	if err := common.ReadJSON(r, &body); err != nil {
		return err
	}

	var streamID string
	if body.StreamID == nil {
		streamID = "st_" + strings.ReplaceAll(common.UUID(), "-", "")
	} else {
		rawID, ok := body.StreamID.(string)
		if !ok {
			return common.BadRequest("stream_id must be a string")
		}
		streamID, err = validateStreamID(rawID)
		if err != nil {
			return err
		}
	}

	ttl, err := clampStreamTTL(body.TTLSeconds)
	if err != nil {
		return err
	}
	exp := time.Now().Unix() + ttl

	maxPeers, err := clampStreamPeers(body.MaxPeers)
	if err != nil {
		return err
	}
	maxBytes, err := validateMaxBytes(body.MaxBytes)
	if err != nil {
		return err
	}

	baseClaims := StreamClaims{
		Typ:      "stream",
		Iss:      inst.ID,
		Sid:      streamID,
		Exp:      exp,
		MaxPeers: maxPeers,
		MaxBytes: maxBytes,
	}
	hostClaims := baseClaims
	hostClaims.Role = "host"
	peerClaims := baseClaims
	peerClaims.Role = "peer"

	hostToken := SignStreamJWT(hostClaims, inst.Secret)
	peerToken := SignStreamJWT(peerClaims, inst.Secret)

	scheme := "ws"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "wss"
	}
	wsEndpoint := scheme + "://" + r.Host + "/v1/channel/" + url.PathEscape(inst.Name) + "/streams/" + url.PathEscape(streamID) + "/connect"

	resp := map[string]any{
		"stream_id":       streamID,
		"expires_at":      exp,
		"max_peers":       maxPeers,
		"max_frame_bytes": maxStreamFrameBytes,
		"ws_endpoint":     wsEndpoint,
		"host_token":      hostToken,
		"peer_token":      peerToken,
		"host_protocols":  []string{wsProtocol, wsTokenProtocolPrefix + hostToken},
		"peer_protocols":  []string{wsProtocol, wsTokenProtocolPrefix + peerToken},
	}
	if maxBytes != nil {
		resp["max_bytes"] = *maxBytes
	}
	common.WriteJSON(w, http.StatusCreated, resp)
	return nil
}

// --- GET /streams/{streamId}/connect -------------------------------------

func (h *Handler) connectStream(w http.ResponseWriter, r *http.Request) error {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return common.NewError(http.StatusUpgradeRequired, "expected a WebSocket upgrade", "INVALID_ARGUMENT")
	}
	streamID, err := validateStreamID(r.PathValue("streamId"))
	if err != nil {
		return err
	}
	picked, err := upgradeToken(r)
	if err != nil {
		return err
	}
	if picked == nil {
		return common.Unauthenticated("missing token")
	}
	token := picked.token

	peek := PeekStreamClaims(token)
	if peek == nil || peek.Iss == "" {
		return common.Unauthenticated("invalid token")
	}
	inst := h.Reg.GetByID("channel", peek.Iss)
	if inst == nil {
		return common.Unauthenticated("invalid token")
	}
	claims := VerifyStreamJWT(token, inst.Secret)
	if claims == nil {
		return common.Unauthenticated("invalid or expired token")
	}
	if claims.Sid != streamID {
		return common.PermissionDenied("token is not authorized for this stream")
	}

	if err := h.Hub.reserveStream(inst.ID, streamID, claims.MaxPeers, claims.MaxBytes); err != nil {
		return err
	}

	respHeader := http.Header{}
	if picked.echo != "" {
		respHeader.Set("Sec-WebSocket-Protocol", picked.echo)
	}
	ws, err := h.up.Upgrade(w, r, respHeader)
	if err != nil {
		h.Hub.cancelStreamReserve(inst.ID, streamID)
		return nil
	}

	p := &streamPeer{
		id:   common.UUID(),
		role: claims.Role,
		exp:  claims.Exp,
		ws:   ws,
	}
	h.runStreamPeer(inst, streamID, p)
	return nil
}

func (h *Handler) runStreamPeer(inst *control.Instance, streamID string, p *streamPeer) {
	defer p.ws.Close()

	existing, peerCount, ok := h.Hub.attachStreamPeer(inst.ID, streamID, p)
	if !ok {
		p.closeWith(closeByteLimit, "byte limit exceeded")
		return
	}

	defer func() {
		remaining, removed := h.Hub.leaveStreamPeer(inst.ID, streamID, p)
		if removed && len(remaining) > 0 {
			leftFrame := mustJSON(map[string]any{
				"type":  "peer_left",
				"role":  p.role,
				"peers": len(remaining),
			})
			for _, other := range remaining {
				other.sendText(leftFrame)
			}
		}
	}()

	if p.exp > 0 {
		d := time.Until(time.Unix(p.exp, 0))
		if d <= 0 {
			p.closeWith(closeTokenExpired, "token expired")
			return
		}
		expTimer := time.AfterFunc(d, func() {
			p.closeWith(closeTokenExpired, "token expired")
		})
		defer expTimer.Stop()
	}

	joinedFrame := mustJSON(map[string]any{
		"type":  "peer_joined",
		"role":  p.role,
		"peers": peerCount,
	})
	for _, other := range existing {
		other.sendText(joinedFrame)
	}
	p.sendText(mustJSON(map[string]any{
		"type":            "ready",
		"role":            p.role,
		"peers":           peerCount,
		"max_frame_bytes": maxStreamFrameBytes,
	}))

	for {
		mt, reader, err := p.ws.NextReader()
		if err != nil {
			return
		}
		payload, err := io.ReadAll(io.LimitReader(reader, maxStreamFrameBytes+1))
		if err != nil {
			return
		}

		switch mt {
		case websocket.TextMessage:
			if string(payload) == "ping" {
				p.sendText([]byte("pong"))
				continue
			}
			var cmd struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(payload, &cmd) == nil && cmd.Type == "ping" {
				p.sendText([]byte(`{"type":"pong"}`))
				continue
			}
			p.sendText(mustJSON(map[string]any{
				"type":    "error",
				"message": "binary frames required",
			}))
		case websocket.BinaryMessage:
			if len(payload) > maxStreamFrameBytes {
				p.closeWith(closeFrameTooLarge, "frame too large")
				return
			}
			h.Hub.relayStreamBinary(inst.ID, streamID, p, payload)
		}
	}
}
