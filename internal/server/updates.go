package server

import (
	"context"
	"strings"
	"time"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/logging"
	"github.com/lucasskywalker64/anilist-arr-sync/internal/updater"
)

const updateStatusCacheTTL = 15 * time.Minute

type cachedUpdateStatus struct {
	owner          string
	currentVersion string
	status         updater.Status
	fetchedAt      time.Time
}

type updateStatusSlot struct {
	nextSeq     uint64
	minWriteSeq uint64
	cached      *cachedUpdateStatus
}

func (s *Server) currentUpdateStatusTime() time.Time {
	if s.updateStatusNow != nil {
		return s.updateStatusNow()
	}
	return time.Now()
}

func (s *Server) updateStatusSlotLocked(branch string) *updateStatusSlot {
	if s.updateStatusCache == nil {
		s.updateStatusCache = make(map[string]*updateStatusSlot)
	}
	slot := s.updateStatusCache[branch]
	if slot == nil {
		slot = &updateStatusSlot{}
		s.updateStatusCache[branch] = slot
	}
	return slot
}

func normalizeUpdateBranch(branch string) string {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return "main"
	}
	return branch
}

func (s *Server) resolveUpdateStatus(ctx context.Context, refresh bool) updater.Status {
	branch := normalizeUpdateBranch(s.Config().UpdateBranch)
	owner, _ := s.updater.EffectiveOwnership()
	now := s.currentUpdateStatusTime()

	s.updateStatusMu.Lock()
	slot := s.updateStatusSlotLocked(branch)
	if !refresh && slot.cached != nil &&
		slot.cached.owner == owner &&
		slot.cached.currentVersion == s.updater.Current.Version &&
		now.Sub(slot.cached.fetchedAt) < updateStatusCacheTTL {
		status := cloneUpdateStatus(slot.cached.status)
		s.updateStatusMu.Unlock()
		s.diagnosticsRecorder().RecordServerCache("updateStatus", "hit")
		s.updater.CheckLocalRestrictions(ctx, &status)
		s.applyRestartRestriction(&status)
		decorateReleaseFlags(&status)
		return status
	}
	slot.nextSeq++
	reqSeq := slot.nextSeq
	s.updateStatusMu.Unlock()
	if refresh {
		s.diagnosticsRecorder().RecordServerCache("updateStatus", "refresh")
	} else {
		s.diagnosticsRecorder().RecordServerCache("updateStatus", "miss")
	}

	status, statusErr := s.updater.Status(ctx)
	statusBranch := normalizeUpdateBranch(status.Branch)
	releases, feedErr := s.updater.FetchReleases(ctx, statusBranch)

	releasesSource := "github"
	releasesError := ""
	if feedErr != nil {
		releases = updater.EmbeddedReleases()
		releasesSource = "embedded"
		releasesError = updater.FriendlyReleaseFeedError(feedErr)
		logging.Component("updater").Warn("release feed fetch failed", "branch", statusBranch, "err", logging.RedactError(feedErr, false))
	}

	status.Branch = statusBranch
	status.ReleasesSource = releasesSource
	status.ReleasesError = releasesError
	status.Releases = releases
	if len(releases) > 0 && (status.Owner == "Docker" || status.LatestCommit == "") {
		status.LatestVersion = releases[0].Version
		status.UpdateAvailable = updater.IsNewerVersion(status.CurrentVersion, releases[0].Version)
	}

	cacheable := releasesSource == "github" &&
		(status.Owner == "Docker" || (statusErr == nil && status.LatestCommit != "") || (s.updater.PublicKey == "" && statusErr != nil))
	if cacheable {
		if statusBranch == branch && normalizeUpdateBranch(s.Config().UpdateBranch) == branch {
			s.updateStatusMu.Lock()
			slot := s.updateStatusSlotLocked(branch)
			if reqSeq >= slot.minWriteSeq {
				slot.minWriteSeq = reqSeq
				slot.cached = &cachedUpdateStatus{
					owner:          status.Owner,
					currentVersion: status.CurrentVersion,
					status:         cloneUpdateStatus(status),
					fetchedAt:      s.currentUpdateStatusTime(),
				}
			}
			s.updateStatusMu.Unlock()
		}
	} else if refresh {
		s.updateStatusMu.Lock()
		slot := s.updateStatusSlotLocked(branch)
		if reqSeq >= slot.minWriteSeq {
			slot.minWriteSeq = reqSeq
			slot.cached = nil
		}
		s.updateStatusMu.Unlock()
	}

	s.updater.CheckLocalRestrictions(ctx, &status)
	s.applyRestartRestriction(&status)
	decorateReleaseFlags(&status)
	return status
}

func (s *Server) applyRestartRestriction(status *updater.Status) {
	if status.Owner == "Docker" {
		return
	}
	if reason := s.updateRestriction(); reason != "" {
		status.CanUpdate = false
		status.Reason = reason
	}
}

func decorateReleaseFlags(s *updater.Status) {
	for i := range s.Releases {
		s.Releases[i].Installed = s.Releases[i].Version == s.CurrentVersion
		s.Releases[i].Latest = s.LatestVersion != "" && s.Releases[i].Version == s.LatestVersion
		s.Releases[i].Installable = s.Releases[i].Latest && s.CanUpdate
	}
}

func cloneUpdateStatus(in updater.Status) updater.Status {
	out := in
	if len(in.Releases) > 0 {
		out.Releases = make([]updater.ReleaseEntry, len(in.Releases))
		for i, rel := range in.Releases {
			copied := rel
			if len(rel.Sections) > 0 {
				copied.Sections = make([]updater.ReleaseSection, len(rel.Sections))
				for j, sec := range rel.Sections {
					secCopy := sec
					if len(sec.Items) > 0 {
						secCopy.Items = make([]updater.ReleaseItem, len(sec.Items))
						copy(secCopy.Items, sec.Items)
					}
					copied.Sections[j] = secCopy
				}
			}
			out.Releases[i] = copied
		}
	}
	return out
}
