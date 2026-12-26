package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	gs "github.com/parren/hoval-ultrasource-agent/pkg/googlesheet"
	us "github.com/parren/hoval-ultrasource-agent/pkg/ultrasource"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{t: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func (s *fakeSheet) checkDatedNote(n, want string) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	r := s.rows[n]
	if len(r) <= int(cellDate) {
		return fmt.Errorf("%s[%d] should be %q, is %v", n, cellDate, want, r)
	}
	if got := r[cellDate]; got != want {
		return fmt.Errorf("%s date/note = %q, want %q (row=%v)", n, got, want, r)
	}
	return nil
}

func (s *fakeSheet) checkSent(n, want string) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	r := s.rows[n]
	if len(r) <= int(cellSent) {
		return fmt.Errorf("%s[%d] should be %q, is %v", n, cellSent, want, r)
	}
	if got := r[cellSent]; got != want {
		return fmt.Errorf("%s sent = %q, want %q (row=%v)", n, got, want, r)
	}
	return nil
}

func (s *fakeSheet) checkWant(n, want string) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	r := s.rows[n]
	if len(r) <= int(cellUser) {
		return fmt.Errorf("%s[%d] should be %q, is %v", n, cellUser, want, r)
	}
	if got := r[cellUser]; got != want {
		return fmt.Errorf("%s want = %q, want %q (row=%v)", n, got, want, r)
	}
	return nil
}

type failingWriteSheet struct {
	*fakeSheet
	failWrites bool
}

func (f *failingWriteSheet) Write(ctx context.Context, sheetId, rng string, vals [][]interface{}) error {
	if f.failWrites {
		return fmt.Errorf("sheet offline")
	}
	return f.fakeSheet.Write(ctx, sheetId, rng, vals)
}

func (f *failingWriteSheet) BatchWrite(ctx context.Context, sheetId string, updates []gs.RangeValues) error {
	if f.failWrites {
		return fmt.Errorf("sheet offline")
	}
	return f.fakeSheet.BatchWrite(ctx, sheetId, updates)
}

func waitUntil(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func seedOccupiedSheet(s *fakeSheet, wt string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.rows["heating_program"] = fakeRow{"konstant", "konstant", "konstant", ""}
	s.rows["water_program"] = fakeRow{"konstant", "konstant", "konstant", ""}
	s.rows["room_temp"] = fakeRow{"22", "22", "22", ""}
	s.rows["water_temp"] = fakeRow{wt, wt, wt, ""}
	s.rows["pause"] = fakeRow{"ein", "ein", "ein", ""}
	s.rows["auto_pause"] = fakeRow{"aus", "aus", "aus", ""}
}

func TestTimeRangesWrapMidnight(t *testing.T) {
	tr, err := ParseTimeRanges([]string{"22:30-06:30", "12:00-13:00"})
	if err != nil {
		t.Fatal(err)
	}
	loc := time.Local
	cases := []struct {
		h, m int
		want bool
		rem  time.Duration
	}{
		{23, 0, true, 7*time.Hour + 30*time.Minute},
		{5, 45, true, 45 * time.Minute},
		{6, 30, false, 0},
		{12, 15, true, 45 * time.Minute},
		{15, 0, false, 0},
	}
	for _, tc := range cases {
		ts := time.Date(2026, 12, 26, tc.h, tc.m, 0, 0, loc)
		got, rem := tr.Contains(ts)
		if got != tc.want || rem != tc.rem {
			t.Errorf("%02d:%02d: got (%v, %v), want (%v, %v)", tc.h, tc.m, got, rem, tc.want, tc.rem)
		}
	}
}

func TestPauseResumeAndSheetOverrides(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	clk := newFakeClock(time.Date(2026, 12, 26, 20, 0, 0, 0, time.Local))
	parser, can := initCan()
	sheetClient, sheet := initSheet(ctx)
	seedOccupiedSheet(sheet, "55")

	statePath := filepath.Join(t.TempDir(), "hoval_state.json")
	cfg := Config{
		UpdateCurrentSettings: true,
		ApplyDesiredSettings:  true,
		CanPollingInterval:    tick,
		SheetPollingInterval:  step * 10,
		ControlInterval:       tick,
		StateFile:             statePath,
		EnableSheetControls:   true,
		Now:                   clk.Now,
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	// Seed initial CAN values.
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.HeatingProgramId, "Konstant"))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.WaterProgramId, "Konstant"))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredConstantWaterTempId, float32(55)))
	waitUntil(t, "initial CAN sync", func() bool {
		return ctrl.Status().WaterProgram == "konstant"
	})
	can.clearXmit()

	if err := ctrl.PauseFor(time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := can.checkXmit(us.IsSet, us.HeatingProgramId, "Standby"); err != nil {
		t.Fatal(err)
	}
	if err := can.checkXmit(us.IsSet, us.WaterProgramId, "Standby"); err != nil {
		t.Fatal(err)
	}
	// Column B (Want) stays konstant, C (Sent) stays short "standby", E gets note.
	if err := sheet.checkWant("heating_program", "konstant"); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkSent("heating_program", "standby"); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkDatedNote("heating_program", "Pause bis 21:00"); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkWant("pause", "1h"); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkDatedNote("pause", "Pause bis 21:00"); err != nil {
		t.Fatal(err)
	}

	// Simulate CAN reporting standby (which drops rwt to 10) and charging stopped;
	// Want must NOT be overwritten and EVUBlocked must stay false during pause.
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.HeatingProgramId, "Standby"))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.WaterProgramId, "Standby"))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredWaterTempId, float32(10)))
	time.Sleep(step)
	if err := sheet.checkWant("heating_program", "konstant"); err != nil {
		t.Fatal(err)
	}
	if ctrl.Status().EVUBlocked {
		t.Fatalf("expected EVUBlocked=false while paused in standby")
	}

	// Advance clock past expiry and verify automatic restore to konstant.
	can.clearXmit()
	clk.Advance(61 * time.Minute)
	waitUntil(t, "pause expiry restore", func() bool {
		return !ctrl.Status().PauseActive
	})
	if ctrl.Status().EVUBlocked {
		t.Fatalf("expected EVUBlocked=false right after resume while CAN still reports standby")
	}
	if err := can.checkXmit(us.IsSet, us.HeatingProgramId, "Konstant"); err != nil {
		t.Fatal(err)
	}
	if err := can.checkXmit(us.IsSet, us.WaterProgramId, "Konstant"); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkDatedNote("heating_program", ""); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkWant("pause", "ein"); err != nil {
		t.Fatal(err)
	}
}

func TestPauseExpiryWorksOffline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	clk := newFakeClock(time.Date(2026, 12, 26, 20, 0, 0, 0, time.Local))
	parser, can := initCan()
	fs := &fakeSheet{rows: map[string]fakeRow{}}
	seedOccupiedSheet(fs, "50")
	wrapped := &failingWriteSheet{fakeSheet: fs}
	sheetClient := gs.NewClient(ctx, wrapped, gs.Config{})

	cfg := Config{
		UpdateCurrentSettings: true,
		CanPollingInterval:    tick,
		ControlInterval:       tick,
		Now:                   clk.Now,
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	if err := ctrl.PauseFor(30 * time.Minute); err != nil {
		t.Fatal(err)
	}
	can.clearXmit()
	wrapped.failWrites = true
	clk.Advance(31 * time.Minute)

	waitUntil(t, "offline pause expiry", func() bool {
		return !ctrl.Status().PauseActive
	})
	if err := can.checkXmit(us.IsSet, us.HeatingProgramId, "Konstant"); err != nil {
		t.Fatal(err)
	}
	if err := can.checkXmit(us.IsSet, us.WaterProgramId, "Konstant"); err != nil {
		t.Fatal(err)
	}
}

func TestScheduledPauseDefaultOffAndSkipCurrentWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	clk := newFakeClock(time.Date(2026, 12, 26, 22, 45, 0, 0, time.Local))
	parser, can := initCan()
	sheetClient, sheet := initSheet(ctx)
	seedOccupiedSheet(sheet, "50")
	ranges, err := ParseTimeRanges([]string{"22:30-23:45", "06:00-07:30"})
	if err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		UpdateCurrentSettings: true,
		CanPollingInterval:    tick,
		ControlInterval:       tick,
		PauseTimeRanges:       ranges,
		Now:                   clk.Now,
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	time.Sleep(step)
	if ctrl.Status().PauseActive {
		t.Fatalf("expected auto-pause to be OFF by default")
	}

	// Enable auto-pause while inside 22:30-23:45.
	if err := ctrl.SetAutoPause(true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "scheduled pause entered", func() bool {
		st := ctrl.Status()
		return st.PauseActive && st.PauseScheduled
	})

	// Manual resume skips only the remainder of the current window.
	if err := ctrl.Resume(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(step)
	if ctrl.Status().PauseActive {
		t.Fatalf("expected manual EIN to skip rest of 22:30-23:45 window")
	}

	// Next morning window still pauses automatically.
	clk.Set(time.Date(2026, 12, 27, 6, 5, 0, 0, time.Local))
	waitUntil(t, "next morning scheduled pause", func() bool {
		st := ctrl.Status()
		return st.PauseActive && st.PauseScheduled
	})
}

func TestRestartRecovery(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "hoval_state.json")
	baseTime := time.Date(2026, 12, 26, 14, 0, 0, 0, time.Local)
	st := persistedState{
		PauseActive:      true,
		PauseUntil:       baseTime.Add(-5 * time.Minute),
		SavedHeatingProg: "konstant",
		SavedWaterProg:   "konstant",
		BoostActive:      true,
		BoostBaseWT:      "55",
		BoostTargetWT:    "61",
		BoostStartedAt:   baseTime.Add(-3 * time.Minute),
	}
	if err := saveState(statePath, st); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	parser, can := initCan()
	sheetClient, sheet := initSheet(ctx)
	seedOccupiedSheet(sheet, "55")

	cfg := Config{
		UpdateCurrentSettings: true,
		CanPollingInterval:    tick,
		ControlInterval:       tick,
		StateFile:             statePath,
		Now:                   func() time.Time { return baseTime },
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	waitUntil(t, "startup recovery", func() bool {
		s := ctrl.Status()
		return !s.UpdatedAt.IsZero() && !s.PauseActive && !s.BoostActive
	})
	if err := can.checkXmit(us.IsSet, us.HeatingProgramId, "Konstant"); err != nil {
		t.Fatal(err)
	}
	if err := can.checkXmit(us.IsSet, us.WaterProgramId, "Konstant"); err != nil {
		t.Fatal(err)
	}
	if err := can.checkXmit(us.IsSet, us.DesiredConstantWaterTempId, float32(55)); err != nil {
		t.Fatal(err)
	}
}

func TestProactiveDHWFastDropSteadyAndCooldown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	clk := newFakeClock(time.Date(2026, 12, 26, 9, 0, 0, 0, time.Local))
	parser, can := initCan()
	sheetClient, sheet := initSheet(ctx)
	seedOccupiedSheet(sheet, "50")

	cfg := Config{
		UpdateCurrentSettings: true,
		ApplyDesiredSettings:  true,
		CanPollingInterval:    tick,
		SheetPollingInterval:  step * 50,
		ControlInterval:       tick,
		ProactiveDHWEnabled:   true,
		Now:                   clk.Now,
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	// Seed baseline at 50°C, upper=49°C, lower=46°C, rwt=50°C, dht=34°C.
	sendBaseline := func(wt, rwt, up, lo, dht float32) {
		can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.WaterProgramId, "Konstant"))
		can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredConstantWaterTempId, wt))
		can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredWaterTempId, rwt))
		can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempHigherId, up))
		can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, dht))
		can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, lo))
	}
	sendBaseline(50, 50, 49, 46, 34)
	waitUntil(t, "proactive armed", func() bool {
		return ctrl.Status().ProactiveDHWArmed
	})

	// Standby drift to 40°C (slow drop over >6m) must NOT trigger.
	clk.Advance(10 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(40)))
	time.Sleep(step)
	if ctrl.Status().BoostActive {
		t.Fatalf("slow standby drift should not trigger proactive boost")
	}

	// Fast shower drop: 40°C -> 34°C within 2m triggers immediately!
	clk.Advance(2 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(34)))
	waitUntil(t, "fast-drop boost started", func() bool {
		return ctrl.Status().BoostActive
	})
	if err := can.checkXmit(us.IsSet, us.DesiredConstantWaterTempId, float32(55)); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkDatedNote("water_temp", "Nachladen"); err != nil {
		t.Fatal(err)
	}

	// Two consecutive dht >= 55°C readings confirm charging and revert to 50°C.
	can.clearXmit()
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, float32(60.5)))
	time.Sleep(step)
	if !ctrl.Status().BoostActive {
		t.Fatalf("expected boost to wait for 2 consecutive charging readings")
	}
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, float32(60.5)))
	waitUntil(t, "boost reverted after charge confirmed", func() bool {
		return !ctrl.Status().BoostActive
	})
	if err := can.checkXmit(us.IsSet, us.DesiredConstantWaterTempId, float32(50)); err != nil {
		t.Fatal(err)
	}
	if err := sheet.checkDatedNote("water_temp", ""); err != nil {
		t.Fatal(err)
	}

	// Cooldown blocks another fast drop for 90m.
	can.clearXmit()
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, float32(34)))
	clk.Advance(10 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(42)))
	clk.Advance(2 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(25)))
	time.Sleep(step)
	if ctrl.Status().BoostActive {
		t.Fatalf("expected 90m cooldown to block immediate re-boost")
	}

	// After cooldown expires, steady cold lo < 30°C for 6m triggers.
	clk.Advance(90 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(25)))
	time.Sleep(step)
	if ctrl.Status().BoostActive {
		t.Fatalf("expected steady fallback to wait 6m debounce")
	}
	clk.Advance(6 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(25)))
	waitUntil(t, "steady fallback boost started", func() bool {
		return ctrl.Status().BoostActive
	})

	// EVU block before charge confirmed aborts WITHOUT consuming cooldown.
	can.clearXmit()
	clk.Advance(3 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredWaterTempId, float32(10)))
	waitUntil(t, "EVU abort", func() bool {
		return !ctrl.Status().BoostActive
	})
	if err := can.checkXmit(us.IsSet, us.DesiredConstantWaterTempId, float32(50)); err != nil {
		t.Fatal(err)
	}

	// Once EVU clears, steady cold retries cleanly (cooldown was not consumed).
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredWaterTempId, float32(50)))
	waitUntil(t, "EVU cleared", func() bool {
		return !ctrl.Status().EVUBlocked
	})
	clk.Advance(1 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(25)))
	time.Sleep(step)
	clk.Advance(6 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(25)))
	waitUntil(t, "post-EVU retry boost", func() bool {
		return ctrl.Status().BoostActive
	})
}

func TestProactiveDHWInactiveAt40AndSkipsLegionellaReset(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	clk := newFakeClock(time.Date(2026, 12, 26, 10, 0, 0, 0, time.Local))
	parser, can := initCan()
	sheetClient, sheet := initSheet(ctx)
	seedOccupiedSheet(sheet, "40")

	cfg := Config{
		UpdateCurrentSettings:  true,
		ApplyDesiredSettings:   true,
		ApplyAutomaticSettings: true,
		CanPollingInterval:     tick,
		SheetPollingInterval:   step * 50,
		ControlInterval:        tick,
		ProactiveDHWEnabled:    true,
		Now:                    clk.Now,
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.WaterProgramId, "Konstant"))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredConstantWaterTempId, float32(40)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredWaterTempId, float32(40)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, float32(34)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(40)))
	time.Sleep(step)
	clk.Advance(2 * time.Minute)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(25)))
	time.Sleep(step)
	if ctrl.Status().BoostActive || ctrl.Status().ProactiveDHWArmed {
		t.Fatalf("proactive DHW must stay inactive at 40°C")
	}

	// Raise base water_temp to 55°C and trigger manual boost to 61°C.
	sheet.simulateUser("water_temp", "55")
	sheet.lock.Lock()
	sheet.rows["water_temp"][cellSent] = "55"
	sheet.rows["water_temp"][cellHave] = "55"
	sheet.lock.Unlock()
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredConstantWaterTempId, float32(55)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredWaterTempId, float32(55)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempHigherId, float32(55)))
	waitUntil(t, "armed at 55°C", func() bool {
		return ctrl.Status().ProactiveDHWArmed
	})

	if err := ctrl.TriggerDHWBoost(); err != nil {
		t.Fatal(err)
	}
	if ctrl.Status().BoostTargetWT != "61" {
		t.Fatalf("BoostTargetWT = %q, want 61", ctrl.Status().BoostTargetWT)
	}

	// Simulate high sensor temps; Legionella auto-reset must NOT drop Want to 50°C during boost.
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempHigherId, float32(60)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempLowerId, float32(60)))
	time.Sleep(step)
	if err := sheet.checkWant("water_temp", "55"); err != nil {
		t.Fatal(err)
	}
}

func TestSheetControlSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	clk := newFakeClock(time.Date(2026, 12, 26, 18, 0, 0, 0, time.Local))
	parser, can := initCan()
	sheetClient, sheet := initSheet(ctx)
	seedOccupiedSheet(sheet, "55")

	cfg := Config{
		UpdateCurrentSettings: true,
		ApplyDesiredSettings:  true,
		CanPollingInterval:    tick,
		SheetPollingInterval:  step,
		ControlInterval:       tick,
		EnableSheetControls:   true,
		Now:                   clk.Now,
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	sheet.simulateUser("auto_pause", "an")
	waitUntil(t, "auto_pause enabled from sheet", func() bool {
		return ctrl.Status().AutoPauseEnabled
	})

	sheet.simulateUser("pause", "45m")
	waitUntil(t, "45m pause started from sheet", func() bool {
		return ctrl.Status().PauseActive
	})
	if err := sheet.checkDatedNote("pause", "Pause bis 18:45"); err != nil {
		t.Fatal(err)
	}

	sheet.simulateUser("pause", "ein")
	waitUntil(t, "resumed from sheet", func() bool {
		return !ctrl.Status().PauseActive
	})
}

func TestOnEventCallbacks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	clk := newFakeClock(time.Date(2026, 12, 26, 10, 0, 0, 0, time.Local))
	parser, can := initCan()
	sheetClient, sheet := initSheet(ctx)
	seedOccupiedSheet(sheet, "55")

	var mu sync.Mutex
	var events []string
	cfg := Config{
		UpdateCurrentSettings: true,
		ApplyDesiredSettings:  true,
		CanPollingInterval:    tick,
		SheetPollingInterval:  step * 50,
		ControlInterval:       tick,
		ProactiveDHWEnabled:   true,
		Now:                   clk.Now,
		OnEvent: func(now time.Time, event, detail string) {
			mu.Lock()
			events = append(events, event+"|"+detail)
			mu.Unlock()
		},
	}
	ctrl := NewController(sheetClient, parser, can, nil, cfg)
	go ctrl.Run(ctx)

	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.WaterProgramId, "Konstant"))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredConstantWaterTempId, float32(55)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredWaterTempId, float32(55)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.ActualWaterTempHigherId, float32(54)))
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, float32(34)))
	waitUntil(t, "armed", func() bool { return ctrl.Status().ProactiveDHWArmed })

	if err := ctrl.TriggerDHWBoost(); err != nil {
		t.Fatal(err)
	}
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, float32(63)))
	time.Sleep(step)
	can.simulateFrame(mustBuildFrame(t, us.IsAnswer, us.DesiredHeaterTempId, float32(63)))
	waitUntil(t, "boost done", func() bool { return !ctrl.Status().BoostActive })

	if err := ctrl.SetAutoPause(true); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.PauseFor(30 * time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Resume(); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"boost_start|manual target=60 base=55",
		"boost_done|charging confirmed base=55",
		"auto_pause|manual:on",
		"pause|manual:30m",
		"resume|manual",
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Errorf("event[%d] = %q, want %q", i, events[i], want[i])
		}
	}
}
