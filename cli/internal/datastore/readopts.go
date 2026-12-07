package datastore

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/altlimit/altengine/cli/internal/common"
)

// maxReadStaleMs is the most staleness a read may ask to tolerate, as hosted.
const maxReadStaleMs = 60_000

// checkReadOptions holds a read's `consistency` and `max_stale_ms` (body first, then query
// string) to what hosted accepts. Hosted, `eventual` lets a read be served from a short-lived
// cache; locally every read is strong, so a valid value changes nothing — but an invalid one is
// refused, as it is there, rather than working here and failing on deploy.
func checkReadOptions(r *http.Request, body any) error {
	obj, _ := body.(map[string]any)
	q := r.URL.Query()
	pick := func(key string) (any, bool) {
		if v, ok := obj[key]; ok && v != nil {
			return v, true
		}
		if q.Has(key) {
			return q.Get(key), true
		}
		return nil, false
	}
	if v, ok := pick("consistency"); ok {
		if v != "strong" && v != "eventual" {
			return common.BadRequest("consistency must be 'strong' or 'eventual'")
		}
	}
	if v, ok := pick("max_stale_ms"); ok {
		n, isNum := v.(float64)
		if s, isStr := v.(string); isStr {
			// Number("") and Number("  ") are 0 in the hosted runtime.
			if t := strings.TrimSpace(s); t == "" {
				n, isNum = 0, true
			} else if f, err := strconv.ParseFloat(t, 64); err == nil {
				n, isNum = f, true
			}
		}
		if !isNum || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > maxReadStaleMs {
			return common.BadRequest(fmt.Sprintf("max_stale_ms must be between 0 and %d", maxReadStaleMs))
		}
	}
	return nil
}

// readShapedForRead is common.ReadShaped for the three read routes, adding checkReadOptions.
// The options are checked even when the body is empty, since they may come in the query string.
func readShapedForRead(r *http.Request, out any, validate func(any) error) error {
	var shape any
	if err := common.ReadShaped(r, out, func(v any) error {
		shape = v
		if validate != nil {
			return validate(v)
		}
		return nil
	}); err != nil {
		return err
	}
	return checkReadOptions(r, shape)
}
