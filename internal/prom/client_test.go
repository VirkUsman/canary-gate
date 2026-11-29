package prom

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, status int, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func vector(vals ...string) string {
	var items []string
	for _, v := range vals {
		items = append(items, `{"metric":{},"value":[1700000000.5,"`+v+`"]}`)
	}
	return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(items, ",") + `]}}`
}

func TestQuerySuccess(t *testing.T) {
	var gotQuery, gotTime, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery, gotTime, gotPath = r.URL.Query().Get("query"), r.URL.Query().Get("time"), r.URL.Path
		_, _ = w.Write([]byte(vector("0.0123")))
	}))
	defer srv.Close()
	c, _ := NewClient(srv.URL+"/", time.Second)
	at := time.Unix(1700000001, 0)
	s, err := c.Query(context.Background(), `sum(rate(x[5m]))`, at)
	if err != nil {
		t.Fatal(err)
	}
	if s.Value != 0.0123 || !s.Timestamp.Equal(time.Unix(1700000000, 500_000_000)) {
		t.Fatalf("sample %+v", s)
	}
	if gotQuery != `sum(rate(x[5m]))` || gotPath != "/api/v1/query" || gotTime != "1700000001.000" {
		t.Fatalf("request: q=%q path=%q time=%q", gotQuery, gotPath, gotTime)
	}
}

func TestQueryResponses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		check  func(t *testing.T, s Sample, err error)
	}{
		{"empty vector", 200, vector(), func(t *testing.T, _ Sample, err error) {
			if !errors.Is(err, ErrNoData) {
				t.Fatal(err)
			}
		}},
		{"two series", 200, vector("1", "2"), func(t *testing.T, _ Sample, err error) {
			if !errors.Is(err, ErrAmbiguous) {
				t.Fatal(err)
			}
		}},
		{"NaN is returned, not hidden", 200, vector("NaN"), func(t *testing.T, s Sample, err error) {
			if err != nil || !math.IsNaN(s.Value) {
				t.Fatalf("%v %v", s, err)
			}
		}},
		{"+Inf", 200, vector("+Inf"), func(t *testing.T, s Sample, err error) {
			if err != nil || !math.IsInf(s.Value, 1) {
				t.Fatalf("%v %v", s, err)
			}
		}},
		{"scalar", 200, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"3"]}}`, func(t *testing.T, s Sample, err error) {
			if err != nil || s.Value != 3 {
				t.Fatalf("%v %v", s, err)
			}
		}},
		{"matrix unsupported", 200, `{"status":"success","data":{"resultType":"matrix","result":[]}}`, func(t *testing.T, _ Sample, err error) {
			if !errors.Is(err, ErrBadResponse) {
				t.Fatal(err)
			}
		}},
		{"garbage", 200, `<html>`, func(t *testing.T, _ Sample, err error) {
			if !errors.Is(err, ErrBadResponse) {
				t.Fatal(err)
			}
		}},
		{"bad value", 200, vector("abc"), func(t *testing.T, _ Sample, err error) {
			if !errors.Is(err, ErrBadResponse) {
				t.Fatal(err)
			}
		}},
		{"500", 500, "boom", func(t *testing.T, _ Sample, err error) {
			var he *HTTPError
			if !errors.As(err, &he) || he.Status != 500 {
				t.Fatal(err)
			}
		}},
		{"503 html", 503, "<html>unavailable</html>", func(t *testing.T, _ Sample, err error) {
			var he *HTTPError
			if !errors.As(err, &he) || he.Status != 503 {
				t.Fatal(err)
			}
		}},
		{"400 bad query", 400, `{"status":"error","errorType":"bad_data","error":"parse error"}`, func(t *testing.T, _ Sample, err error) {
			var ae *APIError
			if !errors.As(err, &ae) || ae.Type != "bad_data" {
				t.Fatal(err)
			}
		}},
		{"200 with error envelope", 200, `{"status":"error","errorType":"timeout","error":"query timed out"}`, func(t *testing.T, _ Sample, err error) {
			var ae *APIError
			if !errors.As(err, &ae) {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := serve(t, c.status, c.body).Query(context.Background(), "up", time.Now())
			c.check(t, s, err)
		})
	}
}

func TestQueryTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	c, _ := NewClient(srv.URL, 50*time.Millisecond)
	start := time.Now()
	_, err := c.Query(context.Background(), "up", time.Now())
	if err == nil {
		t.Fatal("expected a timeout")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestQueryContextCancel(t *testing.T) {
	c := serve(t, 200, vector("1"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Query(ctx, "up", time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestNewClientRejectsBadURL(t *testing.T) {
	for _, u := range []string{"", "prometheus:9090", "://x"} {
		if _, err := NewClient(u, 0); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestMock(t *testing.T) {
	m := NewMock()
	m.Set("a", Sample{Value: 1}, nil)
	m.Set("b", Sample{}, errors.New("x"))
	if s, err := m.Query(context.Background(), "a", time.Now()); err != nil || s.Value != 1 {
		t.Fatal(s, err)
	}
	if _, err := m.Query(context.Background(), "b", time.Now()); err == nil {
		t.Fatal("want error")
	}
	if _, err := m.Query(context.Background(), "zzz", time.Now()); !errors.Is(err, ErrNoData) {
		t.Fatal(err)
	}
	if got := m.Calls(); len(got) != 3 || got[0] != "a" {
		t.Fatalf("calls %v", got)
	}
}
