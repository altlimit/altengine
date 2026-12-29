package channel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func postStatus(t *testing.T, url, body string, headers http.Header) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest("POST", url, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer devkey")
	for k, vs := range headers {
		req.Header[k] = vs
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func createStreamResp(t *testing.T, base, body string) map[string]any {
	t.Helper()
	code, m := postStatus(t, base+"/streams", body, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST %s/streams -> %d: %v", base, code, m)
	}
	return m
}

func toStrings(v any) []string {
	arr := v.([]any)
	out := make([]string, len(arr))
	for i, x := range arr {
		out[i] = x.(string)
	}
	return out
}

func readJSONFrame(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("read text frame: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text frame, got type %d (%d bytes)", mt, len(data))
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal text frame %q: %v", string(data), err)
	}
	return m
}

func readBinaryFrame(t *testing.T, ws *websocket.Conn) []byte {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("read binary frame: %v", err)
	}
	if mt != websocket.BinaryMessage {
		t.Fatalf("expected binary frame, got type %d (%q)", mt, string(data))
	}
	return data
}

func waitForCloseCode(t *testing.T, ws *websocket.Conn, wantCode int) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, _, err := ws.ReadMessage()
		if err == nil {
			continue
		}
		if !websocket.IsCloseError(err, wantCode) {
			t.Fatalf("got close err %v, want close code %d", err, wantCode)
		}
		return
	}
}

func TestStreamCreateAndValidation(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	base := srv.URL + "/v1/channel/chat"

	// Default create.
	m := createStreamResp(t, base, `{}`)
	sid, ok := m["stream_id"].(string)
	if !ok || !strings.HasPrefix(sid, "st_") || len(sid) <= 3 {
		t.Fatalf("unexpected stream_id: %v", m["stream_id"])
	}
	if m["max_peers"].(float64) != 2 {
		t.Fatalf("max_peers = %v, want 2", m["max_peers"])
	}
	if m["max_frame_bytes"].(float64) != 524288 {
		t.Fatalf("max_frame_bytes = %v, want 524288", m["max_frame_bytes"])
	}
	if _, exists := m["max_bytes"]; exists {
		t.Fatalf("max_bytes should be omitted when unset: %v", m)
	}
	if exp := int64(m["expires_at"].(float64)); exp <= time.Now().Unix()+3500 || exp > time.Now().Unix()+3700 {
		t.Fatalf("unexpected expires_at: %d", exp)
	}
	wsEndpoint := m["ws_endpoint"].(string)
	wantSuffix := "/v1/channel/chat/streams/" + sid + "/connect"
	if !strings.HasPrefix(wsEndpoint, "ws://") || !strings.HasSuffix(wsEndpoint, wantSuffix) {
		t.Fatalf("ws_endpoint = %q, want ws://...%s", wsEndpoint, wantSuffix)
	}
	hostTok := m["host_token"].(string)
	peerTok := m["peer_token"].(string)
	if !LooksLikeJWT(hostTok) || !LooksLikeJWT(peerTok) || hostTok == peerTok {
		t.Fatalf("unexpected tokens: host=%q peer=%q", hostTok, peerTok)
	}
	hostProtos := toStrings(m["host_protocols"])
	peerProtos := toStrings(m["peer_protocols"])
	if len(hostProtos) != 2 || hostProtos[0] != "altengine.v1" || hostProtos[1] != "altengine.token."+hostTok {
		t.Fatalf("host_protocols = %v", hostProtos)
	}
	if len(peerProtos) != 2 || peerProtos[0] != "altengine.v1" || peerProtos[1] != "altengine.token."+peerTok {
		t.Fatalf("peer_protocols = %v", peerProtos)
	}

	// Custom options + TTL clamping.
	custom := createStreamResp(t, base, `{"stream_id":"run_01.a:b-c","ttl_seconds":99999,"max_peers":5,"max_bytes":2048}`)
	if custom["stream_id"] != "run_01.a:b-c" {
		t.Fatalf("stream_id = %v", custom["stream_id"])
	}
	if custom["max_peers"].(float64) != 5 {
		t.Fatalf("max_peers = %v", custom["max_peers"])
	}
	if custom["max_bytes"].(float64) != 2048 {
		t.Fatalf("max_bytes = %v", custom["max_bytes"])
	}
	if exp := int64(custom["expires_at"].(float64)); exp > time.Now().Unix()+14410 {
		t.Fatalf("ttl not clamped to 14400: exp=%d", exp)
	}

	// Validation errors.
	badBodies := []string{
		`{"stream_id":""}`,
		`{"stream_id":"` + strings.Repeat("a", 129) + `"}`,
		`{"stream_id":"bad/id"}`,
		`{"stream_id":"bad id"}`,
		`{"stream_id":123}`,
		`{"max_peers":1}`,
		`{"max_peers":17}`,
		`{"max_peers":2.5}`,
		`{"max_peers":"2"}`,
		`{"ttl_seconds":0}`,
		`{"ttl_seconds":-10}`,
		`{"ttl_seconds":"60"}`,
		`{"max_bytes":0}`,
		`{"max_bytes":-5}`,
		`{"max_bytes":10.5}`,
		`{"max_bytes":"100"}`,
	}
	for _, body := range badBodies {
		code, resp := postStatus(t, base+"/streams", body, nil)
		if code != http.StatusBadRequest {
			t.Fatalf("body %s -> %d (%v), want 400", body, code, resp)
		}
	}
}

func TestStreamBidirectionalBinaryRelay(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	base := srv.URL + "/v1/channel/chat"

	s := createStreamResp(t, base, `{"stream_id":"relay-1","max_peers":3}`)
	endpoint := s["ws_endpoint"].(string)
	hostProtos := toStrings(s["host_protocols"])
	peerTok := s["peer_token"].(string)

	// Connect host via Sec-WebSocket-Protocol.
	hostWS, resp, err := dial(t, endpoint, hostProtos, nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	if hostWS.Subprotocol() != "altengine.v1" {
		t.Fatalf("host subprotocol = %q, want altengine.v1", hostWS.Subprotocol())
	}
	for _, vs := range resp.Header {
		for _, v := range vs {
			if strings.Contains(v, s["host_token"].(string)) {
				t.Fatalf("host token leaked in response header: %v", resp.Header)
			}
		}
	}
	readyHost := readJSONFrame(t, hostWS)
	if readyHost["type"] != "ready" || readyHost["role"] != "host" ||
		readyHost["peers"].(float64) != 1 || readyHost["max_frame_bytes"].(float64) != 524288 {
		t.Fatalf("unexpected host ready frame: %v", readyHost)
	}

	// Connect peer 1 via Authorization header.
	peer1WS, _, err := dial(t, endpoint, nil, http.Header{"Authorization": {"Bearer " + peerTok}})
	if err != nil {
		t.Fatalf("dial peer1: %v", err)
	}
	joined1 := readJSONFrame(t, hostWS)
	if joined1["type"] != "peer_joined" || joined1["role"] != "peer" || joined1["peers"].(float64) != 2 {
		t.Fatalf("unexpected host peer_joined frame: %v", joined1)
	}
	readyPeer1 := readJSONFrame(t, peer1WS)
	if readyPeer1["type"] != "ready" || readyPeer1["role"] != "peer" ||
		readyPeer1["peers"].(float64) != 2 || readyPeer1["max_frame_bytes"].(float64) != 524288 {
		t.Fatalf("unexpected peer1 ready frame: %v", readyPeer1)
	}

	// Connect peer 2 via ?token=.
	peer2WS, _, err := dial(t, endpoint+"?token="+url.QueryEscape(peerTok), nil, nil)
	if err != nil {
		t.Fatalf("dial peer2: %v", err)
	}
	for _, ws := range []*websocket.Conn{hostWS, peer1WS} {
		jf := readJSONFrame(t, ws)
		if jf["type"] != "peer_joined" || jf["role"] != "peer" || jf["peers"].(float64) != 3 {
			t.Fatalf("unexpected peer_joined frame: %v", jf)
		}
	}
	readyPeer2 := readJSONFrame(t, peer2WS)
	if readyPeer2["type"] != "ready" || readyPeer2["peers"].(float64) != 3 {
		t.Fatalf("unexpected peer2 ready frame: %v", readyPeer2)
	}

	// Host -> Peer1 & Peer2 binary payload (raw non-UTF8 bytes with NULs).
	payloadA := []byte{0x00, 0x01, 0xff, 0xfe, 0x7f, 0x80, 'a', 'b', 'c', 0x00}
	if err := hostWS.WriteMessage(websocket.BinaryMessage, payloadA); err != nil {
		t.Fatalf("host write binary: %v", err)
	}
	if got := readBinaryFrame(t, peer1WS); !bytes.Equal(got, payloadA) {
		t.Fatalf("peer1 got %x, want %x", got, payloadA)
	}
	if got := readBinaryFrame(t, peer2WS); !bytes.Equal(got, payloadA) {
		t.Fatalf("peer2 got %x, want %x", got, payloadA)
	}

	// Peer1 -> Host & Peer2 binary payload.
	payloadB := []byte{0xde, 0xad, 0xbe, 0xef, 0x00, 0x42}
	if err := peer1WS.WriteMessage(websocket.BinaryMessage, payloadB); err != nil {
		t.Fatalf("peer1 write binary: %v", err)
	}
	if got := readBinaryFrame(t, hostWS); !bytes.Equal(got, payloadB) {
		t.Fatalf("host got %x, want %x", got, payloadB)
	}
	if got := readBinaryFrame(t, peer2WS); !bytes.Equal(got, payloadB) {
		t.Fatalf("peer2 got %x, want %x", got, payloadB)
	}

	// Text "ping" -> "pong", JSON ping -> JSON pong, arbitrary text -> error.
	if err := hostWS.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	_ = hostWS.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, pong, err := hostWS.ReadMessage()
	if err != nil || mt != websocket.TextMessage || string(pong) != "pong" {
		t.Fatalf("ping reply = (%d, %q, %v), want text pong", mt, string(pong), err)
	}

	if err := hostWS.WriteMessage(websocket.TextMessage, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatalf("write json ping: %v", err)
	}
	jpong := readJSONFrame(t, hostWS)
	if jpong["type"] != "pong" {
		t.Fatalf("json ping reply = %v", jpong)
	}

	if err := hostWS.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatalf("write text: %v", err)
	}
	errFrame := readJSONFrame(t, hostWS)
	if errFrame["type"] != "error" {
		t.Fatalf("unexpected text reply: %v", errFrame)
	}

	// Disconnect peer2 -> host and peer1 get peer_left with peers: 2.
	_ = peer2WS.Close()
	for _, ws := range []*websocket.Conn{hostWS, peer1WS} {
		lf := readJSONFrame(t, ws)
		if lf["type"] != "peer_left" || lf["role"] != "peer" || lf["peers"].(float64) != 2 {
			t.Fatalf("unexpected peer_left frame: %v", lf)
		}
	}
}

func TestStreamJWTIsolation(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	base := srv.URL + "/v1/channel/chat"

	stream := createStreamResp(t, base, `{"stream_id":"iso-1"}`)
	streamTok := stream["host_token"].(string)
	streamEndpoint := stream["ws_endpoint"].(string)

	sub := post(t, base+"/tokens", `{"channels":["room1"],"publish":true}`)
	subTok := sub["token"].(string)
	subEndpoint := sub["ws_endpoint"].(string)

	// 1. Stream token rejected by /subscribe (401).
	_, resp, err := dial(t, subEndpoint, []string{"altengine.v1", "altengine.token." + streamTok}, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stream token on /subscribe: err=%v resp=%v, want 401", err, resp)
	}

	// 2. Stream token rejected by /publish (403).
	code, body := postStatus(t, base+"/publish", `{"channel":"room1","data":"hi"}`, http.Header{
		"Authorization": {"Bearer " + streamTok},
	})
	if code != http.StatusForbidden {
		t.Fatalf("stream token on /publish -> %d (%v), want 403", code, body)
	}

	// 3. Subscriber token rejected by /streams/{streamId}/connect (401).
	_, resp, err = dial(t, streamEndpoint, []string{"altengine.v1", "altengine.token." + subTok}, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("subscriber token on /streams/connect: err=%v resp=%v, want 401", err, resp)
	}

	// 4. Missing token rejected (401).
	_, resp, err = dial(t, streamEndpoint, nil, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token on /streams/connect: err=%v resp=%v, want 401", err, resp)
	}

	// 5. Non-WebSocket GET rejected (426).
	httpURL := strings.Replace(streamEndpoint, "ws://", "http://", 1)
	r, err := http.Get(httpURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain GET on connect -> %d, want 426", r.StatusCode)
	}
}

func TestStreamIDMismatch(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	base := srv.URL + "/v1/channel/chat"

	streamA := createStreamResp(t, base, `{"stream_id":"stream-a"}`)
	streamB := createStreamResp(t, base, `{"stream_id":"stream-b"}`)

	_, resp, err := dial(t, streamB["ws_endpoint"].(string), toStrings(streamA["host_protocols"]), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("mismatched streamId: err=%v resp=%v, want 403", err, resp)
	}
}

func TestStreamMaxPeers(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	base := srv.URL + "/v1/channel/chat"

	s := createStreamResp(t, base, `{"stream_id":"cap-1","max_peers":2}`)
	endpoint := s["ws_endpoint"].(string)
	hostProtos := toStrings(s["host_protocols"])
	peerProtos := toStrings(s["peer_protocols"])

	hostWS, _, err := dial(t, endpoint, hostProtos, nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	readJSONFrame(t, hostWS) // ready

	peer1WS, _, err := dial(t, endpoint, peerProtos, nil)
	if err != nil {
		t.Fatalf("dial peer1: %v", err)
	}
	readJSONFrame(t, hostWS)  // peer_joined
	readJSONFrame(t, peer1WS) // ready

	// 3rd peer must be rejected with 409.
	_, resp, err := dial(t, endpoint, peerProtos, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("3rd peer on max_peers=2: err=%v resp=%v, want 409", err, resp)
	}

	// Closing peer1 frees the slot.
	_ = peer1WS.Close()
	lf := readJSONFrame(t, hostWS)
	if lf["type"] != "peer_left" || lf["peers"].(float64) != 1 {
		t.Fatalf("expected peer_left(1), got %v", lf)
	}

	peer2WS, _, err := dial(t, endpoint, peerProtos, nil)
	if err != nil {
		t.Fatalf("dial peer2 after slot freed: %v", err)
	}
	jf := readJSONFrame(t, hostWS)
	if jf["type"] != "peer_joined" || jf["peers"].(float64) != 2 {
		t.Fatalf("expected peer_joined(2), got %v", jf)
	}
	rf := readJSONFrame(t, peer2WS)
	if rf["type"] != "ready" || rf["peers"].(float64) != 2 {
		t.Fatalf("expected ready(2), got %v", rf)
	}
}

func TestStreamOversizedFrame4409(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	base := srv.URL + "/v1/channel/chat"

	s := createStreamResp(t, base, `{"stream_id":"frame-limit"}`)
	endpoint := s["ws_endpoint"].(string)

	hostWS, _, err := dial(t, endpoint, toStrings(s["host_protocols"]), nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	readJSONFrame(t, hostWS)

	peerWS, _, err := dial(t, endpoint, toStrings(s["peer_protocols"]), nil)
	if err != nil {
		t.Fatalf("dial peer: %v", err)
	}
	readJSONFrame(t, hostWS)
	readJSONFrame(t, peerWS)

	// Exact max frame size (524288 bytes) succeeds.
	exact := bytes.Repeat([]byte{0xab}, maxStreamFrameBytes)
	if err := hostWS.WriteMessage(websocket.BinaryMessage, exact); err != nil {
		t.Fatalf("write exact max frame: %v", err)
	}
	got := readBinaryFrame(t, peerWS)
	if len(got) != maxStreamFrameBytes || !bytes.Equal(got, exact) {
		t.Fatalf("exact frame mismatch: len=%d", len(got))
	}

	// Oversized frame (524289 bytes) closes sender with 4409.
	oversized := bytes.Repeat([]byte{0xcd}, maxStreamFrameBytes+1)
	if err := hostWS.WriteMessage(websocket.BinaryMessage, oversized); err != nil {
		t.Fatalf("write oversized frame: %v", err)
	}
	waitForCloseCode(t, hostWS, 4409)

	// Peer receives peer_left.
	lf := readJSONFrame(t, peerWS)
	if lf["type"] != "peer_left" || lf["role"] != "host" || lf["peers"].(float64) != 1 {
		t.Fatalf("expected peer_left for host, got %v", lf)
	}
}

func TestStreamMaxBytes4402(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	base := srv.URL + "/v1/channel/chat"

	s := createStreamResp(t, base, `{"stream_id":"byte-limit","max_bytes":100}`)
	endpoint := s["ws_endpoint"].(string)

	hostWS, _, err := dial(t, endpoint, toStrings(s["host_protocols"]), nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	readJSONFrame(t, hostWS)

	peerWS, _, err := dial(t, endpoint, toStrings(s["peer_protocols"]), nil)
	if err != nil {
		t.Fatalf("dial peer: %v", err)
	}
	readJSONFrame(t, hostWS)
	readJSONFrame(t, peerWS)

	// 60 bytes host -> peer (total 60).
	p1 := bytes.Repeat([]byte{0x11}, 60)
	if err := hostWS.WriteMessage(websocket.BinaryMessage, p1); err != nil {
		t.Fatalf("write 60: %v", err)
	}
	if !bytes.Equal(readBinaryFrame(t, peerWS), p1) {
		t.Fatal("p1 mismatch")
	}

	// 40 bytes peer -> host (total 100, exact limit).
	p2 := bytes.Repeat([]byte{0x22}, 40)
	if err := peerWS.WriteMessage(websocket.BinaryMessage, p2); err != nil {
		t.Fatalf("write 40: %v", err)
	}
	if !bytes.Equal(readBinaryFrame(t, hostWS), p2) {
		t.Fatal("p2 mismatch")
	}

	// 1 more byte exceeds max_bytes -> both peers closed with 4402.
	if err := hostWS.WriteMessage(websocket.BinaryMessage, []byte{0x33}); err != nil {
		t.Fatalf("write overflow: %v", err)
	}
	waitForCloseCode(t, hostWS, 4402)
	waitForCloseCode(t, peerWS, 4402)
}
