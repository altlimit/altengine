package common

import (
	"net/http"
	"regexp"
	"time"
)

var usagePeriod = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

// EmptyUsage is the hosted GET …/usage response for a month in which nothing was recorded, which
// is every month here: the emulator meters nothing. It has the hosted fields, so a report can be
// written against it, and recorded_from is null rather than the usage reading as free.
func EmptyUsage(r *http.Request, metrics ...string) (map[string]any, error) {
	q := r.URL.Query()
	period := q.Get("period")
	if !q.Has("period") {
		period = time.Now().UTC().Format("2006-01")
	}
	if !usagePeriod.MatchString(period) {
		return nil, BadRequest("period must be a month, as YYYY-MM")
	}
	if ns := q.Get("namespace"); ns != NamespaceDefaultSegment {
		if err := ValidateNamespace(ns); err != nil {
			return nil, err
		}
	}
	if q.Get("cursor") != "" {
		return nil, BadRequest("cursor is not one this endpoint returned")
	}
	none := map[string]any{"storage_gb_months": 0}
	for _, m := range metrics {
		none[m] = 0
	}
	return map[string]any{
		"period": period, "recorded_from": nil, "usage": []any{}, "unattributed": none, "has_more": false, "cursor": nil,
	}, nil
}
