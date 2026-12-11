package common

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEmptyUsage(t *testing.T) {
	out, err := EmptyUsage(httptest.NewRequest("GET", "/usage?namespace=_default", nil), "reads")
	if err != nil || out["period"] != time.Now().UTC().Format("2006-01") || out["recorded_from"] != nil || len(out["usage"].([]any)) != 0 {
		t.Fatalf("usage = %v, %v", out, err)
	}
	if none := out["unattributed"].(map[string]any); len(none) != 2 || none["reads"] != 0 || none["storage_gb_months"] != 0 {
		t.Fatalf("unattributed = %v", none)
	}
	for _, q := range []string{"period=", "period=2026-13", "namespace=%00", "cursor=x"} {
		var apiErr *APIError
		if _, err := EmptyUsage(httptest.NewRequest("GET", "/usage?"+q, nil)); !errors.As(err, &apiErr) || apiErr.Status != 400 {
			t.Errorf("%s: %v, want 400", q, err)
		}
	}
}
