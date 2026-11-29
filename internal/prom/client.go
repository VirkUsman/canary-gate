package prom

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client queries the Prometheus HTTP API (GET /api/v1/query).
type Client struct {
	base *url.URL
	http *http.Client
}

// NewClient builds a client for base, e.g. http://prometheus:9090. A zero
// timeout means 5 seconds; the per-request context can only shorten it.
func NewClient(base string, timeout time.Duration) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("prometheus url %q must look like http://host:port", base)
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{base: u, http: &http.Client{Timeout: timeout}}, nil
}

// HTTPError is a non-2xx answer. Callers can tell a 5xx from a 4xx.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("prometheus returned HTTP %d: %s", e.Status, e.Body)
}

// APIError is Prometheus' own {"status":"error"} envelope.
type APIError struct{ Type, Message string }

func (e *APIError) Error() string { return "prometheus query failed: " + e.Type + ": " + e.Message }

type envelope struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

type vectorItem struct {
	Value [2]json.RawMessage `json:"value"`
}

// Query implements Querier.
func (c *Client) Query(ctx context.Context, promql string, at time.Time) (Sample, error) {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query"
	q := url.Values{}
	q.Set("query", promql)
	q.Set("time", strconv.FormatFloat(float64(at.UnixNano())/1e9, 'f', 3, 64))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Sample{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Sample{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return Sample{}, err
	}
	if resp.StatusCode/100 != 2 {
		// Prometheus puts its own error in a 4xx/5xx JSON body.
		var env envelope
		if json.Unmarshal(body, &env) == nil && env.Status == "error" && resp.StatusCode/100 == 4 {
			return Sample{}, &APIError{Type: env.ErrorType, Message: env.Error}
		}
		return Sample{}, &HTTPError{Status: resp.StatusCode, Body: snippet(body)}
	}
	return parse(body)
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

func parse(body []byte) (Sample, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return Sample{}, fmt.Errorf("%w: %v", ErrBadResponse, err)
	}
	if env.Status == "error" {
		return Sample{}, &APIError{Type: env.ErrorType, Message: env.Error}
	}
	if env.Status != "success" {
		return Sample{}, fmt.Errorf("%w: status %q", ErrBadResponse, env.Status)
	}
	switch env.Data.ResultType {
	case "vector":
		var items []vectorItem
		if err := json.Unmarshal(env.Data.Result, &items); err != nil {
			return Sample{}, fmt.Errorf("%w: %v", ErrBadResponse, err)
		}
		switch len(items) {
		case 0:
			return Sample{}, ErrNoData
		case 1:
			return pair(items[0].Value)
		default:
			return Sample{}, fmt.Errorf("%w (%d series)", ErrAmbiguous, len(items))
		}
	case "scalar":
		var v [2]json.RawMessage
		if err := json.Unmarshal(env.Data.Result, &v); err != nil {
			return Sample{}, fmt.Errorf("%w: %v", ErrBadResponse, err)
		}
		return pair(v)
	default:
		return Sample{}, fmt.Errorf("%w: result type %q", ErrBadResponse, env.Data.ResultType)
	}
}

func pair(v [2]json.RawMessage) (Sample, error) {
	var ts float64
	if err := json.Unmarshal(v[0], &ts); err != nil || math.IsNaN(ts) || ts < 0 || ts > 1e11 {
		return Sample{}, fmt.Errorf("%w: bad timestamp %s", ErrBadResponse, string(v[0]))
	}
	var raw string
	if err := json.Unmarshal(v[1], &raw); err != nil {
		return Sample{}, fmt.Errorf("%w: bad value %s", ErrBadResponse, string(v[1]))
	}
	// ParseFloat understands "NaN", "+Inf" and "-Inf", which Prometheus emits
	// for 0/0 and x/0. They are returned as is: judging them is the caller's job.
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return Sample{}, fmt.Errorf("%w: bad value %q", ErrBadResponse, raw)
	}
	sec := math.Floor(ts)
	return Sample{Value: f, Timestamp: time.Unix(int64(sec), int64((ts-sec)*1e9)).UTC()}, nil
}
