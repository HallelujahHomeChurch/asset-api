package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"log/slog"
	"time"
)

func LiveProgressKey(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:12])
}

type liveSample struct {
	Key                    string
	Seconds, Sequence      int
	Generation             int64
	Pending                bool
	WaitingForSeal, Ending bool
}

type liveClock struct {
	sequence                       int
	initialized, stalled, critical bool
	advances                       int
	since, lastSample              time.Time
}

// Only a forward sequence counts. Repairs may change revision and
// last_advanced_at without publishing a single new segment.
func (p *liveClock) observe(now time.Time, s liveSample) (string, int) {
	// Three missed ten-second intervals break the observation chain.
	// An old sample can already be outside the alert query window.
	if !p.lastSample.IsZero() && now.Sub(p.lastSample) > 30*time.Second {
		*p = liveClock{}
	}
	p.lastSample = now
	if !p.initialized {
		p.sequence = s.Sequence
		p.initialized = true
	}
	advanced := s.Sequence > p.sequence
	if advanced {
		p.advances += s.Sequence - p.sequence
		p.sequence = s.Sequence
		p.since = time.Time{}
		if p.advances >= 2 {
			p.stalled, p.critical, p.advances = false, false, 0
		}
	}
	if s.WaitingForSeal && !s.Pending {
		// A validated short tail has no publishable work until sealing.
		*p = liveClock{initialized: true, sequence: s.Sequence}
		return "waiting_for_seal", 0
	}
	if !s.Pending {
		wasPending := !p.since.IsZero()
		wasStalled := p.stalled
		*p = liveClock{initialized: true, sequence: s.Sequence}
		if wasStalled {
			return "no_input", 0
		}
		if advanced || wasPending {
			return "caught_up", 0
		}
		return "no_input", 0
	}
	if p.since.IsZero() {
		p.since = now
	}
	age := int(now.Sub(p.since) / time.Second)
	switch {
	case age >= max(60, 5*s.Seconds):
		p.stalled = true
		p.advances = 0
		p.critical = true
		return "critical", age
	case age >= max(30, 3*s.Seconds):
		p.stalled = true
		p.advances = 0
		if p.critical {
			return "critical", age
		}
		return "warning", age
	case p.critical:
		return "recovering", age
	case p.stalled:
		return "warning_recovery", age
	case advanced:
		return "catching_up", age
	default:
		return "pending", age
	}
}

// Bound expensive object lookups to active captures. An unpublished batch
// counts even while its claim is held. Later segments can unlock gap handling
// only after the first complete segment and with a rendition at the next index.
func sampleLive(ctx context.Context, db *sql.DB) ([]liveSample, error) {
	rows, err := db.QueryContext(ctx, `WITH active AS MATERIALIZED (
 SELECT c.id FROM recording_captures c JOIN recording_live l ON l.capture_id=c.id
 WHERE c.terminal_at IS NULL AND c.expires_at>now() AND l.ended_at IS NULL
 AND c.state IN ('uploading','freezing','validating','ready') AND NOT (`+capturePackageTerminal+`)
 ORDER BY c.created_at DESC LIMIT 65)
 SELECT c.id,c.segment_frames/30,l.published_sequence,coalesce(w.dispatch_generation,0),
 jsonb_array_length(l.segments)>l.published_sequence+1 OR (`+liveInputReady+`),
 c.inventory IS NULL AND l.waiting_for_seal_sequence IS NOT DISTINCT FROM jsonb_array_length(l.segments),
 COALESCE(`+liveEndReady+`,false) OR (l.ended AND l.revision>l.published_revision)
 FROM active a JOIN recording_captures c ON c.id=a.id
 JOIN recording_live l ON l.capture_id=c.id
 CROSS JOIN recording_event_wakes w WHERE w.lane='live'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []liveSample
	for rows.Next() {
		var s liveSample
		var id string
		if err := rows.Scan(&id, &s.Seconds, &s.Sequence, &s.Generation, &s.Pending, &s.WaitingForSeal, &s.Ending); err != nil {
			return nil, err
		}
		// An ENDLIST can be pending before CommitLiveEnd or between its
		// commit and the conditional playlist/pointer publication.
		s.Pending = s.Pending || s.Ending
		s.Key = LiveProgressKey(id)
		result = append(result, s)
	}
	return result, rows.Err()
}

// MonitorLiveProgress belongs to the dispatcher process, independent of Job lifetime.
func MonitorLiveProgress(ctx context.Context, db *sql.DB) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	clocks := map[string]liveClock{}
	for {
		poll, cancel := context.WithTimeout(ctx, 2*time.Second)
		samples, err := sampleLive(poll, db)
		cancel()
		now := time.Now()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("recording_live_sampler", "status", "unavailable")
		} else {
			status := "ok"
			if len(samples) > 64 {
				status = "overflow"
			}
			slog.Info("recording_live_sampler", "status", status, "streams", len(samples))
			next := make(map[string]liveClock, len(samples))
			for _, s := range samples {
				clock := clocks[s.Key]
				state, age := clock.observe(now, s)
				next[s.Key] = clock
				slog.Info("recording_live_progress", "stream", s.Key, "sequence", s.Sequence, "generation", s.Generation, "state", state, "age_s", age, "sample_ms", now.UnixMilli(), "ending", s.Ending, "segment_s", s.Seconds)
			}
			clocks = next
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
