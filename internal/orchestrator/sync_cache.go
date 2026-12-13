package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

// syncCache holds per-Sync-Run Servarr read caches so repeated lookups within a
// single sync pass reuse in-memory state without cross-run staleness.
type syncCache struct {
	sonarrLoaded bool
	sonarrErr    error
	seriesByTVDB map[int]servarr.Series

	radarrLoaded bool
	radarrErr    error
	moviesByTMDB map[int]servarr.Movie

	seriesMetadata   map[int]*servarr.Series
	episodesBySeries map[int][]servarr.Episode
	tagsByService    map[*servarr.Client][]servarr.Tag
}

func newSyncCache() *syncCache {
	return &syncCache{
		seriesByTVDB:     make(map[int]servarr.Series),
		moviesByTMDB:     make(map[int]servarr.Movie),
		seriesMetadata:   make(map[int]*servarr.Series),
		episodesBySeries: make(map[int][]servarr.Episode),
		tagsByService:    make(map[*servarr.Client][]servarr.Tag),
	}
}

func cloneSeries(s servarr.Series) *servarr.Series {
	cp := s
	cp.Seasons = slices.Clone(s.Seasons)
	cp.Tags = slices.Clone(s.Tags)
	if s.AddOptions != nil {
		opts := *s.AddOptions
		cp.AddOptions = &opts
	}
	return &cp
}

func cloneMovie(m servarr.Movie) *servarr.Movie {
	cp := m
	cp.Tags = slices.Clone(m.Tags)
	if m.AddOptions != nil {
		opts := *m.AddOptions
		cp.AddOptions = &opts
	}
	return &cp
}

// lookupLocalSeries resolves a series from the per-run Sonarr library snapshot,
// lazily loading GET /api/v3/series on first use and latching load failures.
// Outside a Sync Run (o.cache == nil), it performs an uncached point lookup.
func (o *Orchestrator) lookupLocalSeries(ctx context.Context, tvdbID int) (series *servarr.Series, alreadyReported bool, err error) {
	if o.cache == nil {
		s, lookupErr := o.sonarr.LookupSeriesByTVDBID(ctx, tvdbID)
		return s, false, lookupErr
	}
	if !o.cache.sonarrLoaded {
		all, listErr := o.sonarr.GetAllSeries(ctx)
		o.cache.sonarrLoaded = true
		if listErr != nil {
			o.cache.sonarrErr = listErr
			return nil, false, listErr
		}
		for _, s := range all {
			if s.TVDBID > 0 {
				o.cache.seriesByTVDB[s.TVDBID] = *cloneSeries(s)
			}
		}
	}
	if o.cache.sonarrErr != nil {
		return nil, true, o.cache.sonarrErr
	}
	if s, ok := o.cache.seriesByTVDB[tvdbID]; ok {
		return cloneSeries(s), false, nil
	}
	return nil, false, servarr.ErrNotFound
}

// lookupLocalMovie resolves a movie from the per-run Radarr library snapshot,
// lazily loading GET /api/v3/movie on first use and latching load failures.
// Outside a Sync Run (o.cache == nil), it performs an uncached point lookup.
func (o *Orchestrator) lookupLocalMovie(ctx context.Context, tmdbID int) (movie *servarr.Movie, alreadyReported bool, err error) {
	if o.cache == nil {
		m, lookupErr := o.radarr.LookupMovieByTMDBID(ctx, tmdbID)
		return m, false, lookupErr
	}
	if !o.cache.radarrLoaded {
		all, listErr := o.radarr.GetAllMovies(ctx)
		o.cache.radarrLoaded = true
		if listErr != nil {
			o.cache.radarrErr = listErr
			return nil, false, listErr
		}
		for _, m := range all {
			if m.TMDBID > 0 {
				o.cache.moviesByTMDB[m.TMDBID] = *cloneMovie(m)
			}
		}
	}
	if o.cache.radarrErr != nil {
		return nil, true, o.cache.radarrErr
	}
	if m, ok := o.cache.moviesByTMDB[tmdbID]; ok {
		return cloneMovie(m), false, nil
	}
	return nil, false, servarr.ErrNotFound
}

func (o *Orchestrator) lookupSeriesMetadata(ctx context.Context, tvdbID int) (*servarr.Series, error) {
	if o.cache != nil {
		if cached, ok := o.cache.seriesMetadata[tvdbID]; ok {
			if cached == nil {
				return nil, servarr.ErrNotFound
			}
			return cloneSeries(*cached), nil
		}
	}
	series, err := o.sonarr.LookupSeriesMetadata(ctx, tvdbID)
	if o.cache != nil {
		if errors.Is(err, servarr.ErrNotFound) {
			o.cache.seriesMetadata[tvdbID] = nil
		} else if err == nil && series != nil {
			o.cache.seriesMetadata[tvdbID] = cloneSeries(*series)
		}
	}
	return series, err
}

func (o *Orchestrator) getEpisodes(ctx context.Context, seriesID int, skipCacheIfEmpty bool) ([]servarr.Episode, error) {
	if o.cache != nil {
		if cached, ok := o.cache.episodesBySeries[seriesID]; ok {
			return slices.Clone(cached), nil
		}
	}
	episodes, err := o.sonarr.GetEpisodes(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	if o.cache != nil && (!skipCacheIfEmpty || len(episodes) > 0) {
		o.cache.episodesBySeries[seriesID] = slices.Clone(episodes)
	}
	return episodes, nil
}

func (o *Orchestrator) cachePutSeries(s *servarr.Series) {
	if o.cache == nil || s == nil || s.TVDBID <= 0 {
		return
	}
	o.cache.seriesByTVDB[s.TVDBID] = *cloneSeries(*s)
}

func (o *Orchestrator) cacheInvalidateEpisodes(seriesID int) {
	if o.cache == nil || seriesID <= 0 {
		return
	}
	delete(o.cache.episodesBySeries, seriesID)
}

func (o *Orchestrator) cachePutMovie(m *servarr.Movie) {
	if o.cache == nil || m == nil || m.TMDBID <= 0 {
		return
	}
	o.cache.moviesByTMDB[m.TMDBID] = *cloneMovie(*m)
}

func (o *Orchestrator) cacheClearMovieFile(tmdbID int) {
	if o.cache == nil || tmdbID <= 0 {
		return
	}
	if m, ok := o.cache.moviesByTMDB[tmdbID]; ok {
		m.HasFile = false
		m.MovieFileID = 0
		o.cache.moviesByTMDB[tmdbID] = m
	}
}

func (o *Orchestrator) getTags(ctx context.Context, client *servarr.Client) ([]servarr.Tag, error) {
	if o.cache != nil {
		if tags, ok := o.cache.tagsByService[client]; ok {
			return slices.Clone(tags), nil
		}
	}
	tags, err := client.GetTags(ctx)
	if err != nil {
		return nil, err
	}
	if o.cache != nil {
		o.cache.tagsByService[client] = slices.Clone(tags)
	}
	return tags, nil
}

func (o *Orchestrator) ensureTag(ctx context.Context, client *servarr.Client, label string) (int, error) {
	if o.cache == nil {
		return client.EnsureTag(ctx, label)
	}
	trimmed := strings.TrimSpace(label)
	if trimmed == "" {
		return 0, errors.New("tag label cannot be empty")
	}
	tags, err := o.getTags(ctx, client)
	if err != nil {
		return 0, err
	}
	for _, tag := range tags {
		if strings.EqualFold(strings.TrimSpace(tag.Label), trimmed) {
			return tag.ID, nil
		}
	}
	created, err := client.CreateTag(ctx, trimmed)
	if err != nil {
		return 0, err
	}
	o.cache.tagsByService[client] = append(o.cache.tagsByService[client], *created)
	return created.ID, nil
}
