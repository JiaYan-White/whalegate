package gateway

import "testing"

func TestOriginAllowed(t *testing.T) {
	allow := []string{"http://127.0.0.1", "http://localhost:3000", "*"}
	cases := []struct {
		origin string
		want   bool
	}{
		{"http://127.0.0.1:8787", true},  // portless entry: any port
		{"http://127.0.0.1", true},       // exact host
		{"http://localhost:3000", true},  // exact origin
		{"http://localhost:5173", false}, // not the listed port, no wildcard match for this entry
		{"http://evil.example", true},    // "*" allows anything
		{"null", false},                  // unparsable/opaque origin
		{"", false},
	}
	// Remove the wildcard for the strict cases so the negative assertions mean
	// something, then check the wildcard separately.
	strict := allow[:2]
	for _, tc := range cases {
		gotStrict := originAllowed(tc.origin, strict)
		if tc.origin == "http://localhost:5173" && gotStrict {
			t.Errorf("%q accepted by strict list", tc.origin)
		}
		if (tc.origin == "http://127.0.0.1:8787" || tc.origin == "http://127.0.0.1" || tc.origin == "http://localhost:3000") && !gotStrict {
			t.Errorf("%q rejected by strict list", tc.origin)
		}
		if tc.origin == "null" || tc.origin == "" {
			if gotStrict {
				t.Errorf("%q accepted", tc.origin)
			}
		}
	}
	if !originAllowed("http://anything.example:9", allow) {
		t.Error("wildcard entry did not allow a foreign origin")
	}
	if originAllowed("ftp://127.0.0.1", strict) {
		t.Error("non-http scheme accepted")
	}
}
