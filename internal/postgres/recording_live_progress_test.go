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
		for i := 10; i < d*3; i += 10 {
			step(i, "pending")
		}
		for i := d * 3; i < max(60, d*5); i += 10 {
			step(i, "warning")
		}
		step(max(60, d*5), "critical")
		for i := max(60, d*5) + 10; i < 160; i += 10 {
			step(i, "critical")
		}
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
	c.observe(now.Add(30*time.Second), s)
	s.Sequence++
	if state, _ := c.observe(now.Add(32*time.Second), s); state != "warning_recovery" {
		t.Fatal(state)
	}
	s.Pending = false
	if state, _ := c.observe(now.Add(33*time.Second), s); state != "no_input" {
		t.Fatal(state)
	}
}

func TestLiveProgressDetectsEndListPublicationWithoutNewSegment(t *testing.T) {
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	id := sealedLiveCapture(t, NewRecordingCaptureStore(db), 24)
	for _, ended := range []bool{false, true} {
		if _, err := db.Exec(`UPDATE recording_live SET segments='[{}]',published_sequence=0,revision=1+$2::boolean::int,published_revision=1,ended=$2 WHERE capture_id=$1`, id, ended); err != nil {
			t.Fatal(err)
		}
		rows, err := sampleLive(t.Context(), db)
		if err != nil || len(rows) != 1 || !rows[0].Pending || !rows[0].Ending || rows[0].Sequence != 0 {
			t.Fatalf("ending=%t pending publication: %+v %v", ended, rows, err)
		}
		var clock liveClock
		for sec := int64(100); sec < 300; sec += 10 {
			clock.observe(time.Unix(sec, 0), rows[0])
		}
		if state, _ := clock.observe(time.Unix(300, 0), rows[0]); state != "critical" {
			t.Fatal("missing ENDLIST was not detected", state)
		}
	}
	if _, err := db.Exec(`UPDATE recording_live SET published_revision=revision, ended_at=now() WHERE capture_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if rows, err := sampleLive(t.Context(), db); err != nil || len(rows) != 0 {
		t.Fatal("published ENDLIST remains pending", rows, err)
	}
}

func TestLiveProgressExcludesConfirmedShortTailWaitingForSeal(t *testing.T) {
	store, c := threeLiveSegments(t)
	if _, err := store.db.Exec(`DELETE FROM recording_capture_objects WHERE capture_id=$1 AND (path LIKE '%seg-000001.m4s' OR path LIKE '%seg-000002.m4s')`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE recording_live SET waiting_for_seal_sequence=0 WHERE capture_id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := sampleLive(t.Context(), store.db)
	if err != nil || len(rows) != 1 || rows[0].Pending {
		t.Fatalf("waiting for seal: %+v %v", rows, err)
	}
	clock := liveClock{stalled: true, critical: true}
	if state, _ := clock.observe(time.Now(), rows[0]); state != "waiting_for_seal" || clock.stalled {
		t.Fatal("short tail reported as stalled", state)
	}
}

func TestLiveProgressResetsAfterIdleOrTwoPublishedSegments(t *testing.T) {
	for _, idle := range []bool{true, false} {
		var clock liveClock
		s := liveSample{Seconds: 10, Sequence: 42, Pending: true}
		for sec := int64(100); sec <= 170; sec += 10 {
			clock.observe(time.Unix(sec, 0), s)
		}
		if idle {
			s.Pending = false
			clock.observe(time.Unix(180, 0), s)
			s.Pending = true
		} else {
			s.Sequence += 2
		}
		if state, _ := clock.observe(time.Unix(190, 0), s); clock.stalled || state == "recovering" {
			t.Errorf("idle=%v inherited stale incident: %s", idle, state)
		}
	}
}

func TestLiveProgressDropsUnobservedTime(t *testing.T) {
	var clock liveClock
	s := liveSample{Seconds: 10, Sequence: 42, Pending: true}
	now := time.Unix(1000, 0)
	clock.observe(now, s)
	if state, age := clock.observe(now.Add(30*time.Second), s); state != "warning" || age != 30 {
		t.Fatal(state, age)
	}
	if state, age := clock.observe(now.Add(340*time.Second), s); state != "pending" || age != 0 {
		t.Fatal("inherited stale clock after sampling gap", state, age)
	}
}
