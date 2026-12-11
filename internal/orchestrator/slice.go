package orchestrator

import (
	"sort"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

func hasMidseasonBoundary(episodes []servarr.Episode, targetSeason int) bool {
	for _, ep := range episodes {
		if ep.SeasonNumber == targetSeason && strings.EqualFold(strings.TrimSpace(ep.FinaleType), "midseason") {
			return true
		}
	}
	return false
}

// scopedEpisodeFileIDs excludes files shared with any episode outside the scope.
func scopedEpisodeFileIDs(episodes []servarr.Episode, episodeIDs []int) []int {
	var fileIDs []int
	for _, ep := range episodes {
		if !containsInt(episodeIDs, ep.ID) || !ep.HasFile || ep.EpisodeFileID <= 0 || containsInt(fileIDs, ep.EpisodeFileID) {
			continue
		}
		shared := false
		for _, other := range episodes {
			if other.EpisodeFileID == ep.EpisodeFileID && !containsInt(episodeIDs, other.ID) {
				shared = true
				break
			}
		}
		if !shared {
			fileIDs = append(fileIDs, ep.EpisodeFileID)
		}
	}
	return fileIDs
}

func partitionSeasonEpisodes(episodes []servarr.Episode, targetSeason int) ([]servarr.Episode, [][]servarr.Episode, bool) {
	var seasonEps []servarr.Episode
	for _, ep := range episodes {
		if ep.SeasonNumber == targetSeason {
			seasonEps = append(seasonEps, ep)
		}
	}
	if len(seasonEps) == 0 {
		return nil, nil, false
	}

	sort.Slice(seasonEps, func(i, j int) bool {
		return seasonEps[i].EpisodeNumber < seasonEps[j].EpisodeNumber
	})

	var slices [][]servarr.Episode
	var currentSlice []servarr.Episode
	hasMidseason := false

	for _, ep := range seasonEps {
		currentSlice = append(currentSlice, ep)
		if strings.EqualFold(strings.TrimSpace(ep.FinaleType), "midseason") {
			hasMidseason = true
			slices = append(slices, currentSlice)
			currentSlice = nil
		}
	}
	if len(currentSlice) > 0 {
		slices = append(slices, currentSlice)
	}
	return seasonEps, slices, hasMidseason
}

func slicePremiereMatches(sl []servarr.Episode, startDate time.Time, tolerance time.Duration) bool {
	if tolerance <= 0 {
		tolerance = 14 * 24 * time.Hour
	}
	var premiere time.Time
	for _, ep := range sl {
		if d, ok := ep.PremiereDate(); ok && !d.IsZero() {
			premiere = d
			break
		}
	}
	if premiere.IsZero() {
		return false
	}
	diff := startDate.Sub(premiere)
	if diff < 0 {
		diff = -diff
	}
	return diff <= tolerance
}

// coversWholeSplitSeason reports whether an AniList entry without an explicit
// Part/Cour marker spans the full Sonarr season despite midseason finale markers.
func coversWholeSplitSeason(
	episodes []servarr.Episode,
	targetSeason int,
	subSeasonNumber int,
	mediaEpisodes int,
	startDate time.Time,
	tolerance time.Duration,
) bool {
	if subSeasonNumber > 0 || mediaEpisodes <= 0 {
		return false
	}
	seasonEps, slices, _ := partitionSeasonEpisodes(episodes, targetSeason)
	if len(slices) <= 1 || mediaEpisodes < len(seasonEps) {
		return false
	}
	if !startDate.IsZero() && !slicePremiereMatches(slices[0], startDate, tolerance) {
		return false
	}
	return true
}

// FindSubSeasonEpisodeSlice partitions the episodes of targetSeason into sub-season slices
// based on Sonarr's midseason finale indicators. If the season is split into multiple parts,
// it selects the slice corresponding to subSeasonNumber (1-indexed) or matching startDate
// within tolerance.
// Returns the episode IDs in the matching slice and true if a split-cour slice was identified.
func FindSubSeasonEpisodeSlice(
	episodes []servarr.Episode,
	targetSeason int,
	subSeasonNumber int,
	startDate time.Time,
	tolerance time.Duration,
) ([]int, bool) {
	_, slices, hasMidseason := partitionSeasonEpisodes(episodes, targetSeason)
	if len(slices) == 0 {
		return nil, false
	}

	// If there is only one slice and no midseason finale, this season has no midseason split
	if len(slices) <= 1 && !hasMidseason {
		return nil, false
	}

	// Match by explicit sub-season number (e.g., Part 2 -> slice 2)
	if subSeasonNumber > 0 {
		idx := subSeasonNumber - 1
		if idx >= 0 && idx < len(slices) {
			ids := make([]int, len(slices[idx]))
			for i, ep := range slices[idx] {
				ids[i] = ep.ID
			}
			return ids, true
		}
		return nil, false
	}

	// Match by air date against slice premieres
	if !startDate.IsZero() {
		for _, sl := range slices {
			if slicePremiereMatches(sl, startDate, tolerance) {
				ids := make([]int, len(sl))
				for i, ep := range sl {
					ids[i] = ep.ID
				}
				return ids, true
			}
		}
	}

	return nil, false
}
