package datastore

import "testing"

// consistency and max_stale_ms are checked on every read route as hosted checks them: a valid
// value reads as usual (locally every read is strong), an invalid one is a 400 — in the body or
// in the query string, and even when the body is empty.
func TestReadOptionsCheckedAsHosted(t *testing.T) {
	e := newRuleEnv(t)
	if status, out := e.call(t, "/c/documents", `{"documents":[{"key":"k1","data":{"x":1}}]}`, "devkey"); status != 200 {
		t.Fatalf("put -> %d %v", status, out)
	}
	routes := map[string]string{
		"/c/documents/get": `"keys":["k1"]`,
		"/c/query":         `"limit":5`,
		"/c/aggregate":     `"metrics":[{"fn":"count","as":"n"}]`,
	}
	for path, base := range routes {
		ok := []struct{ path, body string }{
			{path, `{` + base + `,"consistency":"eventual","max_stale_ms":5000}`},
			{path, `{` + base + `,"consistency":"strong","max_stale_ms":0}`},
			{path, `{` + base + `,"consistency":null}`},
			{path, `{` + base + `,"max_stale_ms":"60000"}`},
			{path + "?consistency=eventual&max_stale_ms=100", `{` + base + `}`},
		}
		for _, c := range ok {
			if status, out := e.call(t, c.path, c.body, "devkey"); status != 200 {
				t.Errorf("%s %s -> %d %v, want 200", c.path, c.body, status, out)
			}
		}
		bad := []struct{ path, body string }{
			{path, `{` + base + `,"consistency":"weak"}`},
			{path, `{` + base + `,"consistency":1}`},
			{path, `{` + base + `,"max_stale_ms":-1}`},
			{path, `{` + base + `,"max_stale_ms":60001}`},
			{path, `{` + base + `,"max_stale_ms":true}`},
			{path, `{` + base + `,"max_stale_ms":"soon"}`},
			{path + "?consistency=", `{` + base + `}`},
			{path + "?max_stale_ms=99999", ``},
			// The body wins over the query string, as hosted.
			{path + "?consistency=eventual", `{` + base + `,"consistency":"weak"}`},
		}
		for _, c := range bad {
			status, out := e.call(t, c.path, c.body, "devkey")
			if er, _ := out["error"].(map[string]any); status != 400 || er["code"] != "INVALID_ARGUMENT" {
				t.Errorf("%s %s -> %d %v, want 400 INVALID_ARGUMENT", c.path, c.body, status, out)
			}
		}
	}
}
