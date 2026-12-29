package channel

import (
	"math"
	"regexp"

	"github.com/altlimit/altengine/cli/internal/common"
)

const (
	maxChannelsPerToken = 100
	defaultTTLSeconds   = 3600
	maxTTLSeconds       = 14400
	maxPresenceIDBytes  = 128

	maxStreamIDBytes        = 128
	maxStreamFrameBytes     = 512 * 1024 // 524288
	defaultStreamPeers      = 2
	maxStreamPeers          = 16
	defaultStreamTTLSeconds = 3600
	maxStreamTTLSeconds     = 14400
	maxSafeInt              = (1 << 53) - 1
)

var (
	channelRe          = regexp.MustCompile(`^[\x20-\x7e]{1,200}$`)
	reservedChannelRe  = regexp.MustCompile(`^__.*__$`)
	presenceIDRe       = regexp.MustCompile(`^[\x20-\x7e]{1,128}$`)
	streamIDRe         = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)
	errMessageTooLarge = common.BadRequest("message exceeds 32768 bytes")
)

// ValidateChannel is the channel-name rule, for a service that names a channel in its own config
// (a mailbox route) and must refuse one the channel service would.
func ValidateChannel(ch string) error { return validateChannel(ch) }

// MaxMessageBytes is the largest framed message ({channel, data, ts}) a publish may carry.
const MaxMessageBytes = maxMessageBytes

func validateChannel(ch string) error {
	if !channelRe.MatchString(ch) || ch[0] == '!' || reservedChannelRe.MatchString(ch) {
		return common.BadRequest("invalid channel name")
	}
	return nil
}

func validateChannelList(v any) ([]string, error) {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return nil, common.BadRequest("channels must be a non-empty array")
	}
	if len(arr) > maxChannelsPerToken {
		return nil, common.BadRequest("too many channels")
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		s, ok := x.(string)
		if !ok {
			return nil, common.BadRequest("channels must be strings")
		}
		if err := validateChannel(s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func clampTTL(v any) int64 {
	n, ok := v.(float64)
	if !ok || n <= 0 {
		return defaultTTLSeconds
	}
	if int64(n) > maxTTLSeconds {
		return maxTTLSeconds
	}
	return int64(n)
}

func validatePresenceID(v any) (string, error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok || !presenceIDRe.MatchString(s) {
		return "", common.BadRequest("invalid presence_id")
	}
	return s, nil
}

// parsePublishMode maps the mint request's `publish` field to a PublishMode string.
func parsePublishMode(v any) (string, error) {
	switch t := v.(type) {
	case nil:
		return "", nil
	case bool:
		if t {
			return "all", nil
		}
		return "", nil
	case string:
		if t == "http" || t == "ws" || t == "all" {
			return t, nil
		}
	}
	return "", common.BadRequest(`invalid publish value; expected true, false, "http", "ws", or "all"`)
}

func validateStreamID(id string) (string, error) {
	if len(id) == 0 || len(id) > maxStreamIDBytes {
		return "", common.BadRequest("stream_id must be 1..128 bytes")
	}
	if !streamIDRe.MatchString(id) {
		return "", common.BadRequest("stream_id may only contain A-Z, a-z, 0-9, _, ., :, and -")
	}
	return id, nil
}

func clampStreamPeers(v any) (int, error) {
	if v == nil {
		return defaultStreamPeers, nil
	}
	n, ok := v.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 2 || n > maxStreamPeers {
		return 0, common.BadRequest("max_peers must be an integer between 2 and 16")
	}
	return int(n), nil
}

func clampStreamTTL(v any) (int64, error) {
	if v == nil {
		return defaultStreamTTLSeconds, nil
	}
	n, ok := v.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
		return 0, common.BadRequest("ttl_seconds must be a positive number")
	}
	ttl := int64(math.Floor(n))
	if ttl < 1 {
		ttl = 1
	}
	if ttl > maxStreamTTLSeconds {
		ttl = maxStreamTTLSeconds
	}
	return ttl, nil
}

func validateMaxBytes(v any) (*int64, error) {
	if v == nil {
		return nil, nil
	}
	n, ok := v.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n <= 0 || n > maxSafeInt {
		return nil, common.BadRequest("max_bytes must be a positive integer")
	}
	val := int64(n)
	return &val, nil
}
