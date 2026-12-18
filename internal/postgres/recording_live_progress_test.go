package postgres

import (
	"hhc/asset-api/internal/migrations"
	"testing"
	"time"
)

func TestLiveProgress(t *testing.T) {
	for _, d := range []int{10, 30} {
		var p liveClock
		now := time.Unix(1000, 0)
		sample := liveSample{Seconds: d, Sequence: -1}
		step := func(seconds int, want string) {
			t.Helper()
			got, _ := p.observe(now.Add(time.Duration(seconds)*time.Second), sample)
			if got != want {
				t.Fatalf("seconds=%d got %s want %s", seconds, got, want)
			}
		}
		step(-100, "no_input")
		sample.Pending = true
		step(0, "pending")
		step(d*3, "warning")
		step(max(60, d*5), "critical")
		sample.Sequence = 0
		step(160, "recovering")
		step(161, "recovering")
		sample.Sequence = 1
		step(162, "catching_up")
		sample.Pending = false
		step(163, "caught_up")
	}
}

func TestLiveProgressPendingOnlyWithCompleteInput(t *testing.T) {
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	id := sealedLiveCapture(t, NewRecordingCaptureStore(db), 23)
	check := func(n int, ready bool) {
		t.Helper()
		rows, err := sampleLive(t.Context(), db)
		if err != nil || len(rows) != n || n != 0 && (rows[0].Pending != ready || rows[0].Key == id) {
			t.Fatal(err, rows)
		}
	}
	check(1, true)
	if _, err := db.Exec(`DELETE FROM recording_capture_objects WHERE capture_id=$1 AND path='720p/seg-000000.m4s'`, id); err != nil {
		t.Fatal(err)
	}
	check(1, false)
	if _, err := db.Exec(`UPDATE recording_live SET ended=true,ended_at=now() WHERE capture_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	check(0, false)
}

func TestLiveProgressWarningRecoveryDoesNotPage(t *testing.T) {
	var c liveClock
	s := liveSample{Pending: true, Seconds: 10, Sequence: 12}
	now := time.Now()
	c.observe(now, s)
	c.observe(now.Add(31*time.Second), s)
	s.Sequence++
	if state, _ := c.observe(now.Add(32*time.Second), s); state != "warning_recovery" {
		t.Fatal(state)
	}
	s.Pending = false
	if state, _ := c.observe(now.Add(33*time.Second), s); state != "no_input" {
		t.Fatal(state)
	}
}
