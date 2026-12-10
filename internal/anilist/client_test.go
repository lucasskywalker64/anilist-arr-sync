package anilist_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/anilist"
)

func TestFetchWatchlist_QueriesGraphQLWithPOSTAndUserAgent(t *testing.T) {
	var mu sync.Mutex
	var capturedMethod string
	var capturedUserAgent string
	var capturedContentType string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedMethod = r.Method
		capturedUserAgent = r.Header.Get("User-Agent")
		capturedContentType = r.Header.Get("Content-Type")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Unlock()

		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     101,
									"status": "CURRENT",
									"media": map[string]any{
										"id":    5001,
										"idMal": 6001,
										"title": map[string]any{
											"romaji":        "Frieren: Beyond Journey's End",
											"english":       "Frieren: Beyond Journey's End",
											"native":        "葬送のフリーレン",
											"userPreferred": "Frieren: Beyond Journey's End",
										},
										"format": "TV",
										"status": "FINISHED",
										"startDate": map[string]any{
											"year":  2023,
											"month": 9,
											"day":   29,
										},
										"episodes": 28,
										"synonyms": []string{"Sousou no Frieren"},
									},
								},
							},
						},
					},
				},
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL)
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username: "testuser",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	method := capturedMethod
	userAgent := capturedUserAgent
	contentType := capturedContentType
	mu.Unlock()

	if method != http.MethodPost {
		t.Errorf("expected POST method, got %q", method)
	}
	if userAgent != "AniList-Arr-Sync/1.0" {
		t.Errorf("expected User-Agent %q, got %q", "AniList-Arr-Sync/1.0", userAgent)
	}
	if contentType != "application/json" {
		t.Errorf("expected Content-Type application/json, got %q", contentType)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	entry := entries[0]
	if entry.ID != 101 {
		t.Errorf("expected entry ID 101, got %d", entry.ID)
	}
	if entry.Media.ID != 5001 {
		t.Errorf("expected media ID 5001, got %d", entry.Media.ID)
	}
	if entry.Media.Title.Romaji != "Frieren: Beyond Journey's End" {
		t.Errorf("expected title Romaji 'Frieren: Beyond Journey's End', got %q", entry.Media.Title.Romaji)
	}
	if entry.Media.Format != "TV" {
		t.Errorf("expected format 'TV', got %q", entry.Media.Format)
	}
}

func TestFetchWatchlist_FiltersStatusAndUnreleased(t *testing.T) {
	var mu sync.Mutex
	var capturedVariables map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		capturedVariables, _ = req["variables"].(map[string]any)
		mu.Unlock()

		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Custom List",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     1,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     1001,
										"format": "TV",
										"status": "RELEASING",
										"title":  map[string]any{"romaji": "Releasing Anime"},
									},
								},
								{
									"id":     2,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     1002,
										"format": "TV",
										"status": "NOT_YET_RELEASED",
										"title":  map[string]any{"romaji": "Future Anime"},
									},
								},
							},
						},
					},
				},
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL)

	t.Run("exclude unreleased media by default", func(t *testing.T) {
		entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
			Username:          "testuser",
			Statuses:          []anilist.MediaListStatus{anilist.StatusCurrent, anilist.StatusPlanning},
			IncludeUnreleased: false,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		mu.Lock()
		vars := capturedVariables
		mu.Unlock()

		statusesRaw, ok := vars["statusIn"].([]any)
		if !ok || len(statusesRaw) != 2 {
			t.Fatalf("expected statusIn with 2 elements in variables, got %#v", vars["statusIn"])
		}

		if len(entries) != 1 {
			t.Fatalf("expected 1 released entry, got %d", len(entries))
		}
		if entries[0].Media.ID != 1001 {
			t.Errorf("expected media ID 1001, got %d", entries[0].Media.ID)
		}
	})

	t.Run("include unreleased media when toggle enabled", func(t *testing.T) {
		entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
			Username:          "testuser",
			IncludeUnreleased: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(entries) != 2 {
			t.Fatalf("expected 2 entries when unreleased included, got %d", len(entries))
		}
	})
}

func TestFetchWatchlist_PaginationMultiChunk(t *testing.T) {
	var chunkRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunkRequests.Add(1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		vars := req["variables"].(map[string]any)

		chunk := 1
		if c, ok := vars["chunk"].(float64); ok {
			chunk = int(c)
		}

		var resp map[string]any
		if chunk == 1 {
			resp = map[string]any{
				"data": map[string]any{
					"MediaListCollection": map[string]any{
						"hasNextChunk": true,
						"lists": []map[string]any{
							{
								"name":   "Chunk 1 List",
								"status": "CURRENT",
								"entries": []map[string]any{
									{
										"id":     1,
										"status": "CURRENT",
										"media": map[string]any{
											"id":     101,
											"format": "TV",
											"status": "FINISHED",
											"title":  map[string]any{"romaji": "Anime 1"},
										},
									},
								},
							},
						},
					},
				},
			}
		} else {
			resp = map[string]any{
				"data": map[string]any{
					"MediaListCollection": map[string]any{
						"hasNextChunk": false,
						"lists": []map[string]any{
							{
								"name":   "Chunk 2 List",
								"status": "CURRENT",
								"entries": []map[string]any{
									{
										"id":     2,
										"status": "CURRENT",
										"media": map[string]any{
											"id":     102,
											"format": "TV",
											"status": "FINISHED",
											"title":  map[string]any{"romaji": "Anime 2"},
										},
									},
								},
							},
						},
					},
				},
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL)
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username:          "testuser",
		IncludeUnreleased: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if chunkRequests.Load() != 2 {
		t.Fatalf("expected 2 chunk requests, got %d", chunkRequests.Load())
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries across chunks, got %d", len(entries))
	}
	if entries[0].Media.ID != 101 || entries[1].Media.ID != 102 {
		t.Errorf("unexpected entry IDs: %d, %d", entries[0].Media.ID, entries[1].Media.ID)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestFetchWatchlist_EnforcesRateLimiting(t *testing.T) {
	var mu sync.Mutex
	requestTimes := make([]time.Time, 0, 2)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		vars := req["variables"].(map[string]any)

		chunk := 1
		if c, ok := vars["chunk"].(float64); ok {
			chunk = int(c)
		}

		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": chunk < 2,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     chunk,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     chunk,
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": fmt.Sprintf("Anime %d", chunk)},
									},
								},
							},
						},
					},
				},
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	// Record dispatch times at RoundTrip entry (immediately after limiter.wait)
	// so cold-start loopback TCP dial latency on request 1 does not shrink the
	// measured gap between request 1 and keep-alive request 2.
	baseTransport := server.Client().Transport
	httpClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			requestTimes = append(requestTimes, time.Now())
			mu.Unlock()
			return baseTransport.RoundTrip(req)
		}),
	}

	// 600 requests per minute = 10 requests per second = 100ms interval
	client := anilist.NewClient(server.URL, anilist.WithRateLimit(600), anilist.WithHTTPClient(httpClient))
	start := time.Now()
	_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username:          "testuser",
		IncludeUnreleased: true,
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	times := make([]time.Time, len(requestTimes))
	copy(times, requestTimes)
	mu.Unlock()

	if len(times) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(times))
	}

	gap := times[1].Sub(times[0])
	if gap < 80*time.Millisecond {
		t.Errorf("expected at least 80ms gap between requests, got %v (total elapsed: %v)", gap, elapsed)
	}
}

func TestFetchWatchlist_RateLimitContextCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":true,"lists":[]}}}`))
	}))
	defer server.Close()

	// Low rate limit: 1 request per minute (60s interval)
	client := anilist.NewClient(server.URL, anilist.WithRateLimit(1))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := client.FetchWatchlist(ctx, anilist.WatchlistFilter{
		Username:          "testuser",
		IncludeUnreleased: true,
	})
	if err == nil {
		t.Fatal("expected error due to context cancellation, got nil")
	}
}

func TestFetchWatchlist_HandlesHTTP429WithRetryAfterSeconds(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		att := attempts.Add(1)
		if att == 1 {
			w.Header().Set("Retry-After", "1") // 1 second
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"errors":[{"message":"Too Many Requests"}]}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     999,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     999,
										"format": "MOVIE",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "Movie After Retry"},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer server.Close()

	// Use fast rate limit and fast backoff unit for tests
	client := anilist.NewClient(
		server.URL,
		anilist.WithRateLimit(60000), // no rate limiter wait
		anilist.WithBackoffBase(10*time.Millisecond),
	)

	start := time.Now()
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username:          "testuser",
		IncludeUnreleased: true,
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts.Load())
	}
	if len(entries) != 1 || entries[0].Media.ID != 999 {
		t.Fatalf("unexpected entries: %#v", entries)
	}
	// Retry-After was 1 second
	if elapsed < 900*time.Millisecond {
		t.Errorf("expected at least 900ms wait for Retry-After: 1, got %v", elapsed)
	}
}

func TestFetchWatchlist_HandlesHTTP429WithRetryAfterDate(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		att := attempts.Add(1)
		if att == 1 {
			// Set Retry-After to 2 seconds in the future formatted as RFC1123 (integer second resolution)
			targetDate := time.Now().Add(2 * time.Second).UTC().Format(http.TimeFormat)
			w.Header().Set("Retry-After", targetDate)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"errors":[{"message":"Too Many Requests"}]}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     888,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     888,
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "Anime After Date Retry"},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer server.Close()

	client := anilist.NewClient(
		server.URL,
		anilist.WithRateLimit(60000),
	)

	start := time.Now()
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username:          "testuser",
		IncludeUnreleased: true,
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts.Load())
	}
	if len(entries) != 1 || entries[0].Media.ID != 888 {
		t.Fatalf("unexpected entries: %#v", entries)
	}
	if elapsed < 800*time.Millisecond {
		t.Errorf("expected at least 800ms wait for date Retry-After, got %v", elapsed)
	}
}

func TestFetchWatchlist_HandlesHTTP429ExponentialBackoffWhenHeaderMissing(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		att := attempts.Add(1)
		if att < 3 {
			// No Retry-After header
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists":        []map[string]any{},
				},
			},
		})
	}))
	defer server.Close()

	client := anilist.NewClient(
		server.URL,
		anilist.WithRateLimit(60000),
		anilist.WithBackoffBase(30*time.Millisecond),
	)

	start := time.Now()
	_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username:          "testuser",
		IncludeUnreleased: true,
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
	// attempt 0: 30ms, attempt 1: 60ms => total >= 90ms
	if elapsed < 80*time.Millisecond {
		t.Errorf("expected exponential backoff delay >= 80ms, got %v", elapsed)
	}
}

func TestFetchWatchlist_HTTP429ExhaustsMaxRetries(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := anilist.NewClient(
		server.URL,
		anilist.WithRateLimit(60000),
		anilist.WithBackoffBase(5*time.Millisecond),
		anilist.WithMaxRetries(3),
	)

	_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username:          "testuser",
		IncludeUnreleased: true,
	})
	if err == nil {
		t.Fatal("expected error when 429 retries exhausted, got nil")
	}
	// initial + 3 retries = 4 attempts
	if attempts.Load() != 4 {
		t.Errorf("expected 4 attempts (1 initial + 3 retries), got %d", attempts.Load())
	}
}

func TestFetchWatchlist_DeduplicatesAcrossCustomLists(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     1,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     42,
										"format": "TV",
										"status": "RELEASING",
										"title":  map[string]any{"romaji": "Duplicate Anime"},
									},
								},
							},
						},
						{
							"name":   "Favorites",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     2,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     42, // same media ID in custom list
										"format": "TV",
										"status": "RELEASING",
										"title":  map[string]any{"romaji": "Duplicate Anime"},
									},
								},
							},
						},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username: "testuser",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(entries) != 1 {
		t.Fatalf("expected 1 deduplicated entry, got %d", len(entries))
	}
	if entries[0].Media.ID != 42 {
		t.Errorf("expected media ID 42, got %d", entries[0].Media.ID)
	}
}

func TestFetchWatchlist_NullIDMalPreserved(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     1,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     101,
										"idMal":  nil, // explicitly null
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "Anime Without MAL"},
									},
								},
								{
									"id":     2,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     102,
										"idMal":  54321,
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "Anime With MAL"},
									},
								},
							},
						},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username: "testuser",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	if entries[0].Media.IDMal != nil {
		t.Errorf("expected nil IDMal for entry 0, got %d", *entries[0].Media.IDMal)
	}
	if entries[1].Media.IDMal == nil || *entries[1].Media.IDMal != 54321 {
		t.Errorf("expected IDMal 54321 for entry 1, got %v", entries[1].Media.IDMal)
	}
}

func TestFetchWatchlist_MultipleGraphQLErrorsJoined(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := map[string]any{
			"errors": []map[string]any{
				{"message": "User not found"},
				{"message": "Rate limit warning"},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username: "missinguser",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	errMsg := err.Error()
	if !strings.Contains(errMsg, "User not found") || !strings.Contains(errMsg, "Rate limit warning") {
		t.Errorf("expected combined error message to contain both errors, got %q", errMsg)
	}
}

func TestFetchWatchlist_NullMediaListCollectionReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": nil,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username: "testuser",
	})
	if err == nil {
		t.Fatal("expected error when MediaListCollection is null, got nil")
	}
	if !strings.Contains(err.Error(), "media list collection not found or inaccessible") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestFetchWatchlist_QueriesCoverImageAndMapsCoverImagePayloads(t *testing.T) {
	var mu sync.Mutex
	var capturedQuery string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		if q, ok := body["query"].(string); ok {
			capturedQuery = q
		}
		mu.Unlock()

		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     1,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     101,
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "Anime With Full Cover"},
										"coverImage": map[string]any{
											"extraLarge": "https://img.anilist.co/media/101/extralarge.jpg",
											"large":      "https://img.anilist.co/media/101/large.jpg",
											"medium":     "https://img.anilist.co/media/101/medium.jpg",
											"color":      "#e4a15d",
										},
									},
								},
								{
									"id":     2,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     102,
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "Anime With Missing Images But Valid Color"},
										"coverImage": map[string]any{
											"extraLarge": nil,
											"large":      nil,
											"medium":     nil,
											"color":      "#43a047",
										},
									},
								},
								{
									"id":     3,
									"status": "CURRENT",
									"media": map[string]any{
										"id":     103,
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "Anime With Null Color Payload"},
										"coverImage": map[string]any{
											"extraLarge": nil,
											"large":      nil,
											"medium":     nil,
											"color":      nil,
										},
									},
								},
							},
						},
					},
				},
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username: "testuser",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	query := capturedQuery
	mu.Unlock()

	// Verify coverImage and fields are requested inside query
	requiredSubstrings := []string{
		"coverImage",
		"extraLarge",
		"large",
		"medium",
		"color",
	}
	for _, sub := range requiredSubstrings {
		if !strings.Contains(query, sub) {
			t.Errorf("expected query to contain %q, but query was:\n%s", sub, query)
		}
	}

	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}

	// Entry 1: valid image URLs present
	e1 := entries[0]
	if e1.Media.CoverImage.ExtraLarge != "https://img.anilist.co/media/101/extralarge.jpg" {
		t.Errorf("expected ExtraLarge URL, got %q", e1.Media.CoverImage.ExtraLarge)
	}
	if e1.Media.CoverImage.Color != "#e4a15d" {
		t.Errorf("expected Color #e4a15d, got %q", e1.Media.CoverImage.Color)
	}
	if gotURL := e1.Media.CoverImageURL(); gotURL != "https://img.anilist.co/media/101/extralarge.jpg" {
		t.Errorf("expected e1 CoverImageURL %q, got %q", "https://img.anilist.co/media/101/extralarge.jpg", gotURL)
	}

	// Entry 2: missing images with valid color
	e2 := entries[1]
	if e2.Media.CoverImage.Color != "#43a047" {
		t.Errorf("expected Color #43a047, got %q", e2.Media.CoverImage.Color)
	}
	if gotURL := e2.Media.CoverImageURL(); gotURL != "https://dummyimage.com/400x600/43a047/43a047.png" {
		t.Errorf("expected e2 CoverImageURL %q, got %q", "https://dummyimage.com/400x600/43a047/43a047.png", gotURL)
	}

	// Entry 3: null color payload
	e3 := entries[2]
	if e3.Media.CoverImage.Color != "" {
		t.Errorf("expected empty Color for null payload, got %q", e3.Media.CoverImage.Color)
	}
	if gotURL := e3.Media.CoverImageURL(); gotURL != "https://dummyimage.com/400x600/2b2d42/2b2d42.png" {
		t.Errorf("expected e3 CoverImageURL default fallback %q, got %q", "https://dummyimage.com/400x600/2b2d42/2b2d42.png", gotURL)
	}
}

func TestFetchWatchlist_PopulatesProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode watchlist request: %v", err)
		}
		if !regexp.MustCompile(`(?s)\bentries\s*\{[^{}]*\bprogress\b`).MatchString(request.Query) {
			t.Errorf("watchlist query does not request entry progress: %s", request.Query)
		}
		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":       101,
									"status":   "CURRENT",
									"progress": 5,
									"media": map[string]any{
										"id":     5001,
										"format": "TV",
										"status": "RELEASING",
										"title": map[string]any{
											"romaji": "Test Anime",
										},
									},
								},
							},
						},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{
		Username: "testuser",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].Progress != 5 {
		t.Errorf("expected Progress 5, got %d", entries[0].Progress)
	}
}

func TestFetchUserMediaListOverview_PaginatedMinimalFields(t *testing.T) {
	var mu sync.Mutex
	var capturedQueries []string
	chunksRequested := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		chunksRequested++
		currentChunk := chunksRequested
		var body struct {
			Query     string `json:"query"`
			Variables struct {
				Chunk int `json:"chunk"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode overview request: %v", err)
		}
		capturedQueries = append(capturedQueries, body.Query)
		mu.Unlock()
		if body.Variables.Chunk != currentChunk {
			t.Errorf("request %d: expected chunk %d, got %d", currentChunk, currentChunk, body.Variables.Chunk)
		}

		var resp map[string]any
		if currentChunk == 1 {
			resp = map[string]any{
				"data": map[string]any{
					"MediaListCollection": map[string]any{
						"hasNextChunk": true,
						"lists": []map[string]any{
							{
								"name":   "Watching",
								"status": "CURRENT",
								"entries": []map[string]any{
									{
										"id":       101,
										"mediaId":  5001,
										"status":   "CURRENT",
										"progress": 7,
									},
								},
							},
						},
					},
				},
			}
		} else {
			resp = map[string]any{
				"data": map[string]any{
					"MediaListCollection": map[string]any{
						"hasNextChunk": false,
						"lists": []map[string]any{
							{
								"name":   "Completed",
								"status": "COMPLETED",
								"entries": []map[string]any{
									{
										"id":       102,
										"mediaId":  5002,
										"status":   "COMPLETED",
										"progress": 24,
									},
								},
							},
							{
								"name":   "Dropped",
								"status": "DROPPED",
								"entries": []map[string]any{
									{
										"id":       103,
										"mediaId":  5003,
										"status":   "DROPPED",
										"progress": 2,
									},
								},
							},
						},
					},
				},
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	overview, err := client.FetchUserMediaListOverview(context.Background(), "testuser")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(overview) != 3 {
		t.Fatalf("expected 3 overview items across 2 chunks, got %d", len(overview))
	}

	mu.Lock()
	queries := capturedQueries
	mu.Unlock()

	if len(queries) != 2 {
		t.Fatalf("expected 2 queries, got %d", len(queries))
	}

	// Verify minimal query requested mediaId, status, progress without heavy media fields
	q := queries[0]
	if !strings.Contains(q, "mediaId") || !strings.Contains(q, "status") || !strings.Contains(q, "progress") {
		t.Errorf("expected minimal overview query to contain mediaId, status, progress; got %s", q)
	}

	if overview[0].MediaID != 5001 || overview[0].Status != anilist.StatusCurrent || overview[0].Progress != 7 {
		t.Errorf("unexpected overview[0]: %+v", overview[0])
	}
	if overview[1].MediaID != 5002 || overview[1].Status != anilist.StatusCompleted || overview[1].Progress != 24 {
		t.Errorf("unexpected overview[1]: %+v", overview[1])
	}
	if overview[2].MediaID != 5003 || overview[2].Status != anilist.StatusDropped || overview[2].Progress != 2 {
		t.Errorf("unexpected overview[2]: %+v", overview[2])
	}
}

func TestFetchWatchlist_CountryOfOrigin(t *testing.T) {
	var capturedQuery string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		capturedQuery = body.Query

		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":     201,
									"status": "CURRENT",
									"media": map[string]any{
										"id":              126403,
										"format":          "ONA",
										"status":          "FINISHED",
										"countryOfOrigin": "CN",
										"title":           map[string]any{"romaji": "Shiguang Dailiren"},
									},
								},
								{
									"id":     202,
									"status": "CURRENT",
									"media": map[string]any{
										"id":              154587,
										"format":          "TV",
										"status":          "FINISHED",
										"countryOfOrigin": "JP",
										"title":           map[string]any{"romaji": "Sousou no Frieren"},
									},
								},
								{
									"id":     203,
									"status": "CURRENT",
									"media": map[string]any{
										"id":              999999,
										"format":          "TV",
										"status":          "FINISHED",
										"countryOfOrigin": nil,
										"title":           map[string]any{"romaji": "Unknown Origin"},
									},
								},
							},
						},
					},
				},
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(capturedQuery, "countryOfOrigin") {
		t.Errorf("expected GraphQL query to select countryOfOrigin, got:\n%s", capturedQuery)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
	if entries[0].Media.CountryOfOrigin != "CN" {
		t.Errorf("entries[0].Media.CountryOfOrigin = %q, want %q", entries[0].Media.CountryOfOrigin, "CN")
	}
	if entries[1].Media.CountryOfOrigin != "JP" {
		t.Errorf("entries[1].Media.CountryOfOrigin = %q, want %q", entries[1].Media.CountryOfOrigin, "JP")
	}
	if entries[2].Media.CountryOfOrigin != "" {
		t.Errorf("entries[2].Media.CountryOfOrigin = %q, want empty string", entries[2].Media.CountryOfOrigin)
	}
}

func TestFetchWatchlist_UnmarshalsUpdatedAt(t *testing.T) {
	var capturedQuery string
	const wantUpdatedAt int64 = 1735689600

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		capturedQuery, _ = req["query"].(string)

		resp := map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": false,
					"lists": []map[string]any{
						{
							"name":   "Watching",
							"status": "CURRENT",
							"entries": []map[string]any{
								{
									"id":        1,
									"status":    "CURRENT",
									"progress":  5,
									"updatedAt": wantUpdatedAt,
									"media": map[string]any{
										"id":     101,
										"format": "TV",
										"status": "RELEASING",
										"title":  map[string]any{"romaji": "Timed Anime"},
									},
								},
								{
									"id":       2,
									"status":   "COMPLETED",
									"progress": 12,
									"media": map[string]any{
										"id":     102,
										"format": "TV",
										"status": "FINISHED",
										"title":  map[string]any{"romaji": "No Timestamp Anime"},
									},
								},
							},
						},
					},
				},
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	entries, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	server.Close()
	if !strings.Contains(capturedQuery, "updatedAt") {
		t.Errorf("expected GraphQL query to select updatedAt, got:\n%s", capturedQuery)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	if entries[0].UpdatedAt != wantUpdatedAt {
		t.Errorf("entries[0].UpdatedAt = %d, want %d", entries[0].UpdatedAt, wantUpdatedAt)
	}
	if entries[1].UpdatedAt != 0 {
		t.Errorf("entries[1].UpdatedAt = %d, want 0", entries[1].UpdatedAt)
	}
}

func TestFetchWatchlist_AdaptsPacingFromRateLimitLimitHeader(t *testing.T) {
	var mu sync.Mutex
	var requestTimes []time.Time

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		requestTimes = append(requestTimes, time.Now())
		n := len(requestTimes)
		mu.Unlock()

		// Report nominal 90 RPM -> client should scale up from 25 RPM (2.4s) to 76 RPM (~789ms).
		w.Header().Set("X-RateLimit-Limit", "90")
		w.Header().Set("X-RateLimit-Remaining", "89")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": n < 2,
					"lists":        []map[string]any{},
				},
			},
		})
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL)
	if _, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requestTimes) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(requestTimes))
	}
	gap := requestTimes[1].Sub(requestTimes[0])
	if gap < 700*time.Millisecond || gap > 1500*time.Millisecond {
		t.Fatalf("expected adapted gap ~789ms (not 2.4s default), got %v", gap)
	}
}

func TestFetchWatchlist_ProactivelyWaitsWhenRemainingZeroWithReset(t *testing.T) {
	var mu sync.Mutex
	var requestTimes []time.Time

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		requestTimes = append(requestTimes, time.Now())
		n := len(requestTimes)
		mu.Unlock()

		if n == 1 {
			w.Header().Set("X-RateLimit-Limit", "30")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Add(2*time.Second).Unix()))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"MediaListCollection": map[string]any{
					"hasNextChunk": n < 2,
					"lists":        []map[string]any{},
				},
			},
		})
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	if _, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requestTimes) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(requestTimes))
	}
	gap := requestTimes[1].Sub(requestTimes[0])
	if gap < 900*time.Millisecond {
		t.Fatalf("expected proactive pause until X-RateLimit-Reset (>=900ms), got %v", gap)
	}
}

func TestFetchWatchlist_HandlesHTTP429WithRateLimitResetFallback(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Add(2*time.Second).Unix()))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`))
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000), anilist.WithBackoffBase(10*time.Millisecond))
	start := time.Now()
	_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts.Load())
	}
	if elapsed < 900*time.Millisecond {
		t.Fatalf("expected wait from X-RateLimit-Reset (>=900ms), got %v", elapsed)
	}
}

func TestFetchWatchlist_HTTP429FailsFastOnShortDeadlineAndSharesCooldown(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))

	ctx1, cancel1 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel1()
	start := time.Now()
	_, err := client.FetchWatchlist(ctx1, anilist.WatchlistFilter{Username: "testuser"})
	elapsed := time.Since(start)

	if !errors.Is(err, anilist.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	var rlErr *anilist.RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfter < 55*time.Second {
		t.Fatalf("expected RateLimitError with ~60s RetryAfter, got %#v", err)
	}
	if elapsed > 150*time.Millisecond {
		t.Fatalf("expected fast fail before 200ms deadline, took %v", elapsed)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}

	// Second call on the same shared client should fail fast from the shared limiter cooldown without hitting upstream.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel2()
	_, err2 := client.FetchWatchlist(ctx2, anilist.WatchlistFilter{Username: "testuser"})
	if !errors.Is(err2, anilist.ErrRateLimited) {
		t.Fatalf("expected second call to fail fast with ErrRateLimited, got %v", err2)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected shared cooldown to prevent second upstream call, got %d calls", calls.Load())
	}
}

func TestFetchWatchlist_RetriesTransient5xxWithBoundedCap(t *testing.T) {
	for _, statusCode := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(fmt.Sprintf("recovers_after_%d", statusCode), func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if attempts.Add(1) <= 2 {
					w.WriteHeader(statusCode)
					_, _ = w.Write([]byte("<html>edge error</html>"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`))
			}))
			defer server.Close()

			client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000), anilist.WithBackoffBase(5*time.Millisecond))
			if _, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"}); err != nil {
				t.Fatalf("expected recovery after transient %d, got %v", statusCode, err)
			}
			if attempts.Load() != 3 {
				t.Fatalf("expected 3 attempts (1 initial + 2 retries), got %d", attempts.Load())
			}
		})
	}

	t.Run("caps_persistent_500_at_two_retries", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000), anilist.WithBackoffBase(5*time.Millisecond))
		_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"})
		if err == nil {
			t.Fatal("expected error on persistent 500")
		}
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 attempts (1 initial + 2 retries), got %d", attempts.Load())
		}
	})

	t.Run("max_retries_zero_disables_5xx_retries", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()

		client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000), anilist.WithMaxRetries(0))
		_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"})
		if err == nil {
			t.Fatal("expected error on 502 with maxRetries=0")
		}
		if attempts.Load() != 1 {
			t.Fatalf("expected 1 attempt with maxRetries=0, got %d", attempts.Load())
		}
	})
}

func TestMediaListCollectionQueriesPassPerChunk500(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	var perChunks []float64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		queries = append(queries, body.Query)
		if pc, ok := body.Variables["perChunk"].(float64); ok {
			perChunks = append(perChunks, pc)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"MediaListCollection":{"hasNextChunk":false,"lists":[]}}}`))
	}))
	defer server.Close()

	client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
	if _, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"}); err != nil {
		t.Fatalf("FetchWatchlist error: %v", err)
	}
	if _, err := client.FetchUserMediaListOverview(context.Background(), "testuser"); err != nil {
		t.Fatalf("FetchUserMediaListOverview error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 2 || len(perChunks) != 2 {
		t.Fatalf("expected 2 queries with perChunk variable, got queries=%d perChunks=%v", len(queries), perChunks)
	}
	for i := range 2 {
		if !strings.Contains(queries[i], "perChunk: $perChunk") {
			t.Errorf("query %d missing perChunk: $perChunk:\n%s", i, queries[i])
		}
		if perChunks[i] != 500 {
			t.Errorf("query %d perChunk = %v, want 500", i, perChunks[i])
		}
	}
}

func TestNon200GraphQLErrorParsing(t *testing.T) {
	t.Run("403_json_outage_message_surfaced", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"message":"The AniList API has been temporarily disabled due to severe stability issues.","status":403}],"data":null}`))
		}))
		defer server.Close()

		client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
		_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"})
		var apiErr *anilist.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *anilist.APIError, got %T (%v)", err, err)
		}
		if apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("StatusCode = %d, want 403", apiErr.StatusCode)
		}
		if !strings.Contains(err.Error(), "temporarily disabled") {
			t.Fatalf("expected outage message in error, got %q", err.Error())
		}

		_, ovErr := client.FetchUserMediaListOverview(context.Background(), "testuser")
		if !strings.Contains(ovErr.Error(), "temporarily disabled") {
			t.Fatalf("expected outage message in overview error, got %q", ovErr.Error())
		}
	})

	t.Run("403_html_body_falls_back_to_status_code", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><body>Access denied</body></html>`))
		}))
		defer server.Close()

		client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
		_, err := client.FetchWatchlist(context.Background(), anilist.WatchlistFilter{Username: "testuser"})
		var apiErr *anilist.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected *anilist.APIError(403), got %v", err)
		}
		if !strings.Contains(err.Error(), "403") {
			t.Fatalf("expected status code 403 in error, got %q", err.Error())
		}
	})
}

func TestFetchProfile_SurfacesRateLimitAndOutageErrors(t *testing.T) {
	t.Run("429_preserves_ErrRateLimited", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer server.Close()

		client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000), anilist.WithMaxRetries(0))
		_, err := client.FetchProfile(context.Background(), "viewer")
		if !errors.Is(err, anilist.ErrRateLimited) {
			t.Fatalf("expected ErrRateLimited, got %v", err)
		}
		var rlErr *anilist.RateLimitError
		if !errors.As(err, &rlErr) || rlErr.RetryAfter != 45*time.Second {
			t.Fatalf("expected RateLimitError(45s), got %#v", err)
		}
		if strings.Contains(strings.ToLower(err.Error()), "could not reach") {
			t.Fatalf("rate limit error should not be masked as reachability error: %q", err.Error())
		}
	})

	t.Run("403_outage_surfaces_graphql_message", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"message":"The AniList API has been temporarily disabled.","status":403}]}`))
		}))
		defer server.Close()

		client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000))
		_, err := client.FetchProfile(context.Background(), "viewer")
		var apiErr *anilist.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected *anilist.APIError(403), got %v", err)
		}
		if !strings.Contains(err.Error(), "temporarily disabled") {
			t.Fatalf("expected outage message, got %q", err.Error())
		}
	})

	t.Run("502_html_returns_APIError", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>Bad Gateway</html>"))
		}))
		defer server.Close()

		client := anilist.NewClient(server.URL, anilist.WithRateLimit(60000), anilist.WithMaxRetries(0))
		_, err := client.FetchProfile(context.Background(), "viewer")
		var apiErr *anilist.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected *anilist.APIError(502), got %v", err)
		}
	})
}
