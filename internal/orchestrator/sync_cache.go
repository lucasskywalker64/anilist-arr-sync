package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/diagnostics"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/servarr"
)

type cachedSeriesMetadata struct {
	series *servarr.Series
	err    error
}

// syncCache holds per-Sync-Run Servarr read caches so repeated lookups within a
// single sync pass reuse in-memory state without cross-run staleness.
type syncCache struct {
	sonarrLoaded bool
	sonarrErr    error
	seriesByTVDB map[int]servarr.Series

	radarrLoaded bool
	radarrErr    error
	moviesByTMDB map[int]servarr.Movie

	seriesMetadata   map[int]cachedSeriesMetadata
	episodesBySeries map[int][]servarr.Episode
	tagsByService    map[*servarr.Client][]servarr.Tag
}

func newSyncCache() *syncCache {
	return &syncCache{
		seriesByTVDB:     make(map[int]servarr.Series),
		moviesByTMDB:     make(map[int]servarr.Movie),
		seriesMetadata:   make(map[int]cachedSeriesMetadata),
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

func (c *syncCache) putSeries(s *servarr.Series) {
	if c == nil || s == nil || s.TVDBID <= 0 {
		return
	}
	c.seriesByTVDB[s.TVDBID] = *cloneSeries(*s)
}

func (c *syncCache) invalidateEpisodes(ctx context.Context, seriesID int) {
	if c == nil || seriesID <= 0 {
		return
	}
	if _, existed := c.episodesBySeries[seriesID]; existed {
		diagnostics.OperationFromContext(ctx).RecordSyncCache("episodesBySeries", "invalidation")
	}
	delete(c.episodesBySeries, seriesID)
}

func (c *syncCache) putMovie(m *servarr.Movie) {
	if c == nil || m == nil || m.TMDBID <= 0 {
		return
	}
	c.moviesByTMDB[m.TMDBID] = *cloneMovie(*m)
}

func (c *syncCache) clearMovieFile(ctx context.Context, tmdbID int) {
	if c == nil || tmdbID <= 0 {
		return
	}
	if m, ok := c.moviesByTMDB[tmdbID]; ok {
		m.HasFile = false
		m.MovieFileID = 0
		c.moviesByTMDB[tmdbID] = m
		diagnostics.OperationFromContext(ctx).RecordSyncCache("moviesByTMDB", "invalidation")
	}
}

// lookupLocalSeries resolves a series from the per-run Sonarr library snapshot,
// lazily loading GET /api/v3/series on first use and latching load failures.
// Outside a Sync Run (o.cache == nil), it performs an uncached point lookup.
func (o *Orchestrator) lookupLocalSeries(ctx context.Context, tvdbID int) (series *servarr.Series, alreadyReported bool, err error) {
	if o.cache == nil {
		s, lookupErr := o.sonarr.LookupSeriesByTVDBID(ctx, tvdbID)
		return s, false, lookupErr
	}
	op := diagnostics.OperationFromContext(ctx)
	if !o.cache.sonarrLoaded {
		op.RecordSyncCache("seriesByTVDB", "miss")
		all, listErr := o.sonarr.GetAllSeries(ctx)
		o.cache.sonarrLoaded = true
		if listErr != nil {
			o.cache.sonarrErr = listErr
			op.RecordDecision(diagnostics.ReasonSharedLibraryFailed)
			return nil, false, listErr
		}
		op.SetLibraryLoaded("sonarr", len(all))
		for _, s := range all {
			if s.TVDBID > 0 {
				o.cache.seriesByTVDB[s.TVDBID] = *cloneSeries(s)
			}
		}
	} else {
		op.RecordSyncCache("seriesByTVDB", "hit")
	}
	if o.cache.sonarrErr != nil {
		op.RecordDecision(diagnostics.ReasonSharedLibraryFailed)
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
	op := diagnostics.OperationFromContext(ctx)
	if !o.cache.radarrLoaded {
		op.RecordSyncCache("moviesByTMDB", "miss")
		all, listErr := o.radarr.GetAllMovies(ctx)
		o.cache.radarrLoaded = true
		if listErr != nil {
			o.cache.radarrErr = listErr
			op.RecordDecision(diagnostics.ReasonSharedLibraryFailed)
			return nil, false, listErr
		}
		op.SetLibraryLoaded("radarr", len(all))
		for _, m := range all {
			if m.TMDBID > 0 {
				o.cache.moviesByTMDB[m.TMDBID] = *cloneMovie(m)
			}
		}
	} else {
		op.RecordSyncCache("moviesByTMDB", "hit")
	}
	if o.cache.radarrErr != nil {
		op.RecordDecision(diagnostics.ReasonSharedLibraryFailed)
		return nil, true, o.cache.radarrErr
	}
	if m, ok := o.cache.moviesByTMDB[tmdbID]; ok {
		return cloneMovie(m), false, nil
	}
	return nil, false, servarr.ErrNotFound
}

func (o *Orchestrator) lookupSeriesMetadata(ctx context.Context, tvdbID int) (*servarr.Series, error) {
	op := diagnostics.OperationFromContext(ctx)
	if o.cache != nil {
		if cached, ok := o.cache.seriesMetadata[tvdbID]; ok {
			op.RecordSyncCache("seriesMetadata", "hit")
			if cached.series != nil {
				return cloneSeries(*cached.series), cached.err
			}
			return nil, cached.err
		}
		op.RecordSyncCache("seriesMetadata", "miss")
	}
	series, err := o.sonarr.LookupSeriesMetadata(ctx, tvdbID)
	if o.cache != nil {
		var stored *servarr.Series
		if err == nil && series != nil {
			stored = cloneSeries(*series)
		}
		o.cache.seriesMetadata[tvdbID] = cachedSeriesMetadata{series: stored, err: err}
	}
	return series, err
}

func (o *Orchestrator) getEpisodes(ctx context.Context, seriesID int) ([]servarr.Episode, error) {
	op := diagnostics.OperationFromContext(ctx)
	if o.cache != nil {
		if cached, ok := o.cache.episodesBySeries[seriesID]; ok {
			op.RecordSyncCache("episodesBySeries", "hit")
			return slices.Clone(cached), nil
		}
		op.RecordSyncCache("episodesBySeries", "miss")
	}
	episodes, err := o.sonarr.GetEpisodes(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	if o.cache != nil && len(episodes) > 0 {
		o.cache.episodesBySeries[seriesID] = slices.Clone(episodes)
	}
	return episodes, nil
}

func (o *Orchestrator) updateSonarrSeries(ctx context.Context, series *servarr.Series) (*servarr.Series, error) {
	updated, err := o.sonarr.UpdateSeries(ctx, series)
	if err != nil {
		return nil, err
	}
	if updated != nil && updated.ID > 0 && len(updated.Seasons) > 0 {
		series = updated
	}
	o.cache.putSeries(series)
	o.cache.invalidateEpisodes(ctx, series.ID)
	return series, nil
}

func (o *Orchestrator) getTags(ctx context.Context, client *servarr.Client) ([]servarr.Tag, error) {
	op := diagnostics.OperationFromContext(ctx)
	if o.cache != nil {
		if tags, ok := o.cache.tagsByService[client]; ok {
			op.RecordSyncCache("tagsByService", "hit")
			return slices.Clone(tags), nil
		}
		op.RecordSyncCache("tagsByService", "miss")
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
