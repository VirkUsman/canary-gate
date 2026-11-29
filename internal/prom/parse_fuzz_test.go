package prom

import "testing"

// parse must never panic and must never return a nil error together with
// an unusable timestamp, whatever bytes arrive.
func FuzzParse(f *testing.F) {
	f.Add([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000.5,"1"]}]}}`))
	f.Add([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1,"NaN"]}}`))
	f.Add([]byte(`{"status":"error","errorType":"x","error":"y"}`))
	f.Add([]byte(`{`))
	f.Add([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"value":[1e308,"1"]}]}}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := parse(b)
		if err == nil && (s.Timestamp.Unix() < 0 || s.Timestamp.Unix() > 1e11) {
			t.Fatalf("nil error with absurd timestamp %v for %q", s.Timestamp, b)
		}
	})
}
