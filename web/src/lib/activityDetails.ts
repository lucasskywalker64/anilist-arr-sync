import type { ActivityRecord } from './types';

export interface ActivitySummary {
  inline: string;
  full: string;
}

interface EpisodeSegment {
  start: number;
  end: number;
  count: number;
}

const MAX_INLINE_SEGMENTS = 3;

function exact(text: string): ActivitySummary {
  return { inline: text, full: text };
}

function padNum(n: number): string {
  return String(n).padStart(2, '0');
}

function parseNonNegInt(value: unknown): number | null {
  if (typeof value === 'number') {
    return Number.isInteger(value) && value >= 0 ? value : null;
  }
  if (typeof value === 'string') {
    const trimmed = value.trim();
    if (/^\d+$/.test(trimmed)) {
      return Number(trimmed);
    }
  }
  return null;
}

function parsePositiveInt(value: unknown): number | null {
  const n = parseNonNegInt(value);
  return n !== null && n > 0 ? n : null;
}

function parseEpisodes(raw: unknown): number[] {
  if (!Array.isArray(raw)) return [];
  const seen = new Set<number>();
  for (const item of raw) {
    const n = parseNonNegInt(item);
    if (n !== null) {
      seen.add(n);
    }
  }
  return [...seen].sort((a, b) => a - b);
}

function collapseEpisodeSegments(sortedEpisodes: number[]): EpisodeSegment[] {
  const segments: EpisodeSegment[] = [];
  for (const ep of sortedEpisodes) {
    const last = segments[segments.length - 1];
    if (last && ep === last.end + 1) {
      last.end = ep;
      last.count += 1;
    } else {
      segments.push({ start: ep, end: ep, count: 1 });
    }
  }
  return segments;
}

function formatEpisodeRanges(season: number, sortedEpisodes: number[]): ActivitySummary {
  const segments = collapseEpisodeSegments(sortedEpisodes);
  const seasonPrefix = `S${padNum(season)}`;
  const formatted = segments.map((seg, idx) => {
    const prefix = idx === 0 ? `${seasonPrefix}E` : 'E';
    if (seg.start === seg.end) {
      return `${prefix}${padNum(seg.start)}`;
    }
    return `${prefix}${padNum(seg.start)}-E${padNum(seg.end)}`;
  });

  const full = formatted.join(', ');
  if (segments.length <= MAX_INLINE_SEGMENTS) {
    return { inline: full, full };
  }

  const remainingEpisodes = segments
    .slice(MAX_INLINE_SEGMENTS)
    .reduce((sum, seg) => sum + seg.count, 0);
  const inline = `${formatted.slice(0, MAX_INLINE_SEGMENTS).join(', ')}, +${remainingEpisodes} more`;
  return { inline, full };
}

function formatBareEpisodeRanges(sortedEpisodes: number[]): ActivitySummary {
  const segments = collapseEpisodeSegments(sortedEpisodes);
  const formatted = segments.map((seg) =>
    seg.start === seg.end ? String(seg.start) : `${seg.start}-${seg.end}`,
  );
  const label = sortedEpisodes.length === 1 ? 'Episode' : 'Episodes';
  const full = `${label} ${formatted.join(', ')}`;
  if (segments.length <= MAX_INLINE_SEGMENTS) {
    return { inline: full, full };
  }
  const remainingEpisodes = segments
    .slice(MAX_INLINE_SEGMENTS)
    .reduce((sum, seg) => sum + seg.count, 0);
  const inline = `${label} ${formatted.slice(0, MAX_INLINE_SEGMENTS).join(', ')}, +${remainingEpisodes} more`;
  return { inline, full };
}

function formatSeasonOnly(season: number): string {
  return season === 0 ? 'Specials' : `Season ${season}`;
}

function parseSeasonsString(raw: unknown): number[] {
  if (typeof raw !== 'string') return [];
  const trimmed = raw.trim();
  if (!trimmed) return [];
  const seen = new Set<number>();
  for (const part of trimmed.split(/[,;\s]+/)) {
    if (!part) continue;
    const n = parseNonNegInt(part);
    if (n !== null) {
      seen.add(n);
    }
  }
  return [...seen].sort((a, b) => a - b);
}

function formatSeasonsScope(seasonsRaw: unknown, episodesRaw: unknown): ActivitySummary | null {
  const seasons = parseSeasonsString(seasonsRaw);
  const episodes = parseEpisodes(episodesRaw);

  if (seasons.length === 1) {
    if (episodes.length > 0) {
      return formatEpisodeRanges(seasons[0], episodes);
    }
    return exact(formatSeasonOnly(seasons[0]));
  }

  if (seasons.length > 1) {
    if (seasons.includes(0)) {
      return exact(seasons.map((s) => formatSeasonOnly(s)).join(', '));
    }
    return exact(`Seasons ${seasons.join(', ')}`);
  }

  if (typeof seasonsRaw === 'string' && seasonsRaw.trim()) {
    return exact(`Seasons ${seasonsRaw.trim()}`);
  }

  if (episodes.length > 0) {
    return formatBareEpisodeRanges(episodes);
  }

  return null;
}

function singleSeasonScope(details: Record<string, unknown>): ActivitySummary | null {
  const season = parseNonNegInt(details.season);
  const episodes = parseEpisodes(details.episodes);

  if (season !== null && episodes.length > 0) {
    return formatEpisodeRanges(season, episodes);
  }
  if (season !== null) {
    return exact(formatSeasonOnly(season));
  }
  if (episodes.length > 0) {
    return formatBareEpisodeRanges(episodes);
  }
  return null;
}

function resolveMediaKind(record: ActivityRecord, details: Record<string, unknown>): 'MOVIE' | 'SERIES' | 'UNKNOWN' {
  const target = (record.targetService || '').toUpperCase();
  if (target === 'RADARR') return 'MOVIE';
  if (target === 'SONARR') return 'SERIES';

  const topMedia = (record.mediaType || '').toUpperCase();
  if (topMedia === 'MOVIE' || topMedia === 'SERIES') return topMedia;

  const detailMedia = typeof details.mediaType === 'string' ? details.mediaType.toUpperCase() : '';
  if (detailMedia === 'MOVIE' || detailMedia === 'SERIES') return detailMedia;

  return 'UNKNOWN';
}

function cleanupQualifier(details: Record<string, unknown>): string {
  if (typeof details.rule === 'string') {
    const rule = details.rule.trim().toUpperCase();
    if (rule.endsWith('_WATCHED')) return 'watched';
    if (rule.endsWith('_COMPLETED')) return 'completed';
    if (rule.endsWith('_DROPPED')) return 'dropped';
  }
  if (typeof details.anilistStatus === 'string') {
    const status = details.anilistStatus.trim().toUpperCase();
    if (status === 'COMPLETED') return 'completed';
    if (status === 'DROPPED') return 'dropped';
  }
  return '';
}

function withQualifier(summary: ActivitySummary, qualifier: string): ActivitySummary {
  if (!qualifier) return summary;
  return {
    inline: `${summary.inline} (${qualifier})`,
    full: `${summary.full} (${qualifier})`,
  };
}

function joinWithScope(prefix: string, scope: ActivitySummary | null): ActivitySummary {
  if (!scope) return exact(prefix);
  return {
    inline: `${prefix} · ${scope.inline}`,
    full: `${prefix} · ${scope.full}`,
  };
}

function humanizeToken(raw: string): string {
  const cleaned = raw.trim().replace(/_/g, ' ').toLowerCase();
  if (!cleaned) return '';
  return cleaned.charAt(0).toUpperCase() + cleaned.slice(1);
}

function formatDeleted(record: ActivityRecord, details: Record<string, unknown>): ActivitySummary {
  const kind = resolveMediaKind(record, details);
  const qualifier = cleanupQualifier(details);

  if (kind === 'MOVIE') {
    return withQualifier(exact('Movie file'), qualifier);
  }

  const season = parseNonNegInt(details.season);
  const episodes = parseEpisodes(details.episodes);
  const filesDeleted = parsePositiveInt(details.filesDeleted);

  if (episodes.length > 0 && season !== null) {
    const isSingleFile = filesDeleted !== null ? filesDeleted === 1 : episodes.length === 1;
    const prefix = isSingleFile ? 'Episode file' : 'Episode files';
    return withQualifier(joinWithScope(prefix, formatEpisodeRanges(season, episodes)), qualifier);
  }

  if (filesDeleted !== null) {
    const countLabel = filesDeleted === 1 ? '1 episode file' : `${filesDeleted} episode files`;
    const scope = season !== null ? exact(formatSeasonOnly(season)) : null;
    return withQualifier(joinWithScope(countLabel, scope), qualifier);
  }

  const scope = singleSeasonScope(details);
  return withQualifier(joinWithScope('Episode files', scope), qualifier);
}

function formatUnmonitored(record: ActivityRecord, details: Record<string, unknown>): ActivitySummary {
  const kind = resolveMediaKind(record, details);
  const qualifier = cleanupQualifier(details);

  if (kind === 'MOVIE') {
    return withQualifier(exact('Movie'), qualifier);
  }

  const scope = singleSeasonScope(details);
  if (scope) {
    return withQualifier(scope, qualifier);
  }
  return kind === 'SERIES' ? withQualifier(exact('Series'), qualifier) : exact('');
}

function formatMonitored(record: ActivityRecord, details: Record<string, unknown>): ActivitySummary {
  const scope = singleSeasonScope(details);
  if (scope) return scope;
  const kind = resolveMediaKind(record, details);
  if (kind === 'MOVIE') return exact('Movie');
  if (kind === 'SERIES') return exact('Series');
  return exact('');
}

function formatAdded(record: ActivityRecord, details: Record<string, unknown>): ActivitySummary {
  const kind = resolveMediaKind(record, details);
  if (kind === 'MOVIE') {
    return exact('Movie');
  }
  const season = parseNonNegInt(details.season);
  if (season !== null) {
    return exact(`Series · ${formatSeasonOnly(season)}`);
  }
  return kind === 'SERIES' ? exact('Series') : exact('');
}

function formatStagedRejected(record: ActivityRecord, details: Record<string, unknown>): ActivitySummary {
  const actionType = typeof details.stagedActionType === 'string'
    ? details.stagedActionType.trim().toUpperCase()
    : '';
  const kind = resolveMediaKind(record, details);
  const episodes = parseEpisodes(details.episodes);
  const scope = singleSeasonScope(details);
  const qualifier = cleanupQualifier(details);

  switch (actionType) {
    case 'ADD_MOVIE':
      return exact('Add movie');
    case 'ADD_SERIES':
      return joinWithScope('Add series', scope);
    case 'MONITOR_SEASON':
      return joinWithScope(episodes.length > 0 ? 'Monitor episodes' : 'Monitor season', scope);
    case 'UNMONITOR_SEASON':
      return withQualifier(
        joinWithScope(episodes.length > 0 ? 'Unmonitor episodes' : 'Unmonitor season', scope),
        qualifier,
      );
    case 'UNMONITOR_MOVIE':
      return withQualifier(exact('Unmonitor movie'), qualifier);
    case 'UNMONITOR_EPISODE':
      return withQualifier(
        joinWithScope(episodes.length === 1 ? 'Unmonitor episode' : 'Unmonitor episodes', scope),
        qualifier,
      );
    case 'DELETE_EPISODE_FILE':
      return withQualifier(
        joinWithScope(episodes.length === 1 ? 'Delete episode file' : 'Delete episode files', scope),
        qualifier,
      );
    case 'DELETE_FILE':
      if (kind === 'MOVIE') {
        return withQualifier(exact('Delete movie file'), qualifier);
      }
      return withQualifier(
        joinWithScope(episodes.length === 1 ? 'Delete episode file' : 'Delete episode files', scope),
        qualifier,
      );
    default: {
      const label = humanizeToken(actionType);
      return label ? joinWithScope(label, scope) : (scope ?? exact(''));
    }
  }
}

function formatQueuedForReview(details: Record<string, unknown>): ActivitySummary {
  const raw = typeof details.queueReason === 'string' ? details.queueReason.trim().toUpperCase() : '';
  let label = '';
  switch (raw) {
    case 'UNMAPPED':
      label = 'Unmapped';
      break;
    case 'SPECIAL_WITHOUT_MAPPING':
      label = 'Special without mapping';
      break;
    case 'MISSING_OVERRIDE_EPISODES':
      label = 'Missing override episodes';
      break;
    default:
      label = humanizeToken(raw);
      break;
  }

  const scope = singleSeasonScope(details);
  if (!label) return scope ?? exact('');
  return joinWithScope(label, scope);
}

function formatMappingScope(record: ActivityRecord, details: Record<string, unknown>): ActivitySummary {
  const kind = resolveMediaKind(record, details);
  if (kind === 'MOVIE') {
    return exact('Movie');
  }
  const scope = formatSeasonsScope(details.seasons, details.episodes);
  if (scope) return scope;
  return kind === 'SERIES' ? exact('Series') : exact('');
}

export function formatActivitySummary(record: ActivityRecord): ActivitySummary {
  const details = record.details ?? {};
  switch (record.eventType) {
    case 'DELETED':
      return formatDeleted(record, details);
    case 'UNMONITORED':
      return formatUnmonitored(record, details);
    case 'MONITORED':
      return formatMonitored(record, details);
    case 'ADDED':
      return formatAdded(record, details);
    case 'STAGED_REJECTED':
      return formatStagedRejected(record, details);
    case 'QUEUED_FOR_REVIEW':
      return formatQueuedForReview(details);
    case 'REVIEW_RESOLVED':
      return formatMappingScope(record, details);
    case 'OVERRIDE_SAVED': {
      const verb = details.updated ? 'Updated' : 'Created';
      const scope = formatMappingScope(record, details);
      return scope.inline ? joinWithScope(verb, scope) : exact(verb);
    }
    case 'OVERRIDE_DELETED':
      return formatMappingScope(record, details);
    case 'IGNORED': {
      const reason =
        (typeof details.ignoreReason === 'string' && details.ignoreReason.trim()) ||
        (record.reason || '').trim();
      return exact(reason);
    }
    case 'UNIGNORED':
      return exact('Removed from blocklist');
    default:
      return exact((record.reason || '').trim());
  }
}
