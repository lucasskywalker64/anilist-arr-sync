package orchestrator_test

import (
	"testing"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/orchestrator"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

func TestFindSubSeasonEpisodeSlice(t *testing.T) {
	episodes := []servarr.Episode{
		{
			ID:            101,
			SeasonNumber:  1,
			EpisodeNumber: 1,
			AirDate:       "2023-01-08",
		},
		{
			ID:            102,
			SeasonNumber:  1,
			EpisodeNumber: 12,
			AirDate:       "2023-03-26",
			FinaleType:    "midseason",
		},
		{
			ID:            103,
			SeasonNumber:  1,
			EpisodeNumber: 13,
			AirDate:       "2023-07-09",
		},
		{
			ID:            104,
			SeasonNumber:  1,
			EpisodeNumber: 24,
			AirDate:       "2023-09-24",
			FinaleType:    "season",
		},
	}

	t.Run("returns false when season has no midseason finale", func(t *testing.T) {
		singlePartEps := []servarr.Episode{
			{ID: 1, SeasonNumber: 1, EpisodeNumber: 1},
			{ID: 2, SeasonNumber: 1, EpisodeNumber: 12, FinaleType: "season"},
		}

		slice, found := orchestrator.FindSubSeasonEpisodeSlice(singlePartEps, 1, 2, time.Time{}, 0)
		if found {
			t.Fatalf("expected found=false for single part season, got slice: %v", slice)
		}
	})

	t.Run("selects part 1 by sub-season number", func(t *testing.T) {
		slice, found := orchestrator.FindSubSeasonEpisodeSlice(episodes, 1, 1, time.Time{}, 0)
		if !found {
			t.Fatal("expected found=true")
		}
		if len(slice) != 2 || slice[0] != 101 || slice[1] != 102 {
			t.Fatalf("expected [101, 102], got %v", slice)
		}
	})

	t.Run("selects part 2 by sub-season number", func(t *testing.T) {
		slice, found := orchestrator.FindSubSeasonEpisodeSlice(episodes, 1, 2, time.Time{}, 0)
		if !found {
			t.Fatal("expected found=true")
		}
		if len(slice) != 2 || slice[0] != 103 || slice[1] != 104 {
			t.Fatalf("expected [103, 104], got %v", slice)
		}
	})

	t.Run("selects part 2 by air date match", func(t *testing.T) {
		startDate := time.Date(2023, 7, 10, 0, 0, 0, 0, time.UTC)
		tolerance := 14 * 24 * time.Hour

		slice, found := orchestrator.FindSubSeasonEpisodeSlice(episodes, 1, 0, startDate, tolerance)
		if !found {
			t.Fatal("expected found=true")
		}
		if len(slice) != 2 || slice[0] != 103 || slice[1] != 104 {
			t.Fatalf("expected [103, 104], got %v", slice)
		}
	})

	t.Run("selects part 1 by air date match", func(t *testing.T) {
		startDate := time.Date(2023, 1, 7, 0, 0, 0, 0, time.UTC)
		tolerance := 14 * 24 * time.Hour

		slice, found := orchestrator.FindSubSeasonEpisodeSlice(episodes, 1, 0, startDate, tolerance)
		if !found {
			t.Fatal("expected found=true")
		}
		if len(slice) != 2 || slice[0] != 101 || slice[1] != 102 {
			t.Fatalf("expected [101, 102], got %v", slice)
		}
	})

	trailingMidseason := []servarr.Episode{
		{
			ID:            201,
			SeasonNumber:  4,
			EpisodeNumber: 1,
			AirDate:       "2026-08-14",
		},
		{
			ID:            202,
			SeasonNumber:  4,
			EpisodeNumber: 12,
			AirDate:       "2026-10-23",
			FinaleType:    "midseason",
		},
	}

	t.Run("trailing midseason finale selects part 1 by sub-season number", func(t *testing.T) {
		slice, found := orchestrator.FindSubSeasonEpisodeSlice(trailingMidseason, 4, 1, time.Time{}, 0)
		if !found {
			t.Fatal("expected found=true")
		}
		if len(slice) != 2 || slice[0] != 201 || slice[1] != 202 {
			t.Fatalf("expected [201, 202], got %v", slice)
		}
	})

	t.Run("trailing midseason finale selects part 1 by air date match", func(t *testing.T) {
		startDate := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
		slice, found := orchestrator.FindSubSeasonEpisodeSlice(trailingMidseason, 4, 0, startDate, 14*24*time.Hour)
		if !found {
			t.Fatal("expected found=true")
		}
		if len(slice) != 2 || slice[0] != 201 || slice[1] != 202 {
			t.Fatalf("expected [201, 202], got %v", slice)
		}
	})

	t.Run("trailing midseason finale rejects missing part 2", func(t *testing.T) {
		slice, found := orchestrator.FindSubSeasonEpisodeSlice(trailingMidseason, 4, 2, time.Time{}, 0)
		if found {
			t.Fatalf("expected found=false when part 2 is not yet listed, got %v", slice)
		}
	})

	t.Run("trailing midseason finale rejects unmatched air date", func(t *testing.T) {
		startDate := time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)
		slice, found := orchestrator.FindSubSeasonEpisodeSlice(trailingMidseason, 4, 0, startDate, 14*24*time.Hour)
		if found {
			t.Fatalf("expected found=false for future cour air date, got %v", slice)
		}
	})
}
