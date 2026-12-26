package agent

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	gs "github.com/parren/hoval-ultrasource-agent/pkg/googlesheet"
	"github.com/parren/hoval-ultrasource-agent/pkg/logfiles"
	temp "github.com/parren/hoval-ultrasource-agent/pkg/temperature"
	us "github.com/parren/hoval-ultrasource-agent/pkg/ultrasource"
)

type Config struct {
	UpdateCurrentSettings      bool
	ApplyDesiredSettings       bool
	ApplyAutomaticSettings     bool
	LogCurrentSettingsToSheet  bool
	LogCurrentSettingsToFiles  bool
	CanPollingInterval         time.Duration
	SheetPollingInterval       time.Duration
	SettingsQueryInterval      time.Duration
	SettingsQueryGap           time.Duration
	SettingsLogToSheetInterval time.Duration
	SettingsLogToFilesInterval time.Duration
	SettingsLogDelay           time.Duration
	SheetFlushDelay            time.Duration
	TemperatureSensors         map[string]string
	LogStore                   logfiles.LogFileStore
	// OnReadings is an optional sink invoked on each file-logging tick with
	// ReportedSettings + sorted TemperatureSensors columns (without a leading
	// timestamp column). When nil, LogStore is used if LogStore.Dir != "".
	OnReadings func(now time.Time, header, row []interface{}) error
	// OnEvent is an optional sink invoked when control state changes (pause,
	// resume, auto_pause, boost_start, boost_done, boost_abort).
	OnEvent func(now time.Time, event, detail string)

	// Local controller state, quiet pauses, and proactive DHW settings.
	StateFile                 string
	ControlInterval           time.Duration
	PauseTimeRanges           TimeRanges
	EnableSheetControls       bool
	ProactiveDHWEnabled       bool
	ProactiveDHWMinWaterTemp  float64
	ProactiveDHWHours         TimeRanges
	ProactiveDHWFastTemp      float64
	ProactiveDHWFastDrop      float64
	ProactiveDHWFastWindow    time.Duration
	ProactiveDHWSteadyTemp    float64
	ProactiveDHWDebounce      time.Duration
	ProactiveDHWCooldown      time.Duration
	ProactiveDHWBoostTimeout  time.Duration
	ProactiveDHWConfirmHits   int
	ProactiveDHWBoostCap      float64
	ProactiveDHWBoostMarginUp float64
	Now                       func() time.Time
}

const (
	defaultControlInterval     = time.Minute
	defaultProactiveMinWT      = 41.0
	defaultProactiveHours      = "07:00-22:00"
	defaultProactiveFastTemp   = 42.0
	defaultProactiveFastDrop   = 5.0
	defaultProactiveFastWindow = 6 * time.Minute
	defaultProactiveSteadyTemp = 30.0
	defaultProactiveDebounce   = 6 * time.Minute
	defaultProactiveCooldown   = 90 * time.Minute
	defaultBoostTimeout        = 15 * time.Minute
	defaultBoostConfirmHits    = 2
	defaultBoostCap            = 61.0
	defaultBoostMarginUp       = 6.0
	dhwChargingHeaterThreshold = 55.0
)

func (c Config) withDefaults() Config {
	if c.ControlInterval <= 0 {
		c.ControlInterval = defaultControlInterval
	}
	if c.ProactiveDHWMinWaterTemp <= 0 {
		c.ProactiveDHWMinWaterTemp = defaultProactiveMinWT
	}
	if len(c.ProactiveDHWHours) == 0 {
		var tr TimeRanges
		_ = tr.Set(defaultProactiveHours)
		c.ProactiveDHWHours = tr
	}
	if c.ProactiveDHWFastTemp <= 0 {
		c.ProactiveDHWFastTemp = defaultProactiveFastTemp
	}
	if c.ProactiveDHWFastDrop <= 0 {
		c.ProactiveDHWFastDrop = defaultProactiveFastDrop
	}
	if c.ProactiveDHWFastWindow <= 0 {
		c.ProactiveDHWFastWindow = defaultProactiveFastWindow
	}
	if c.ProactiveDHWSteadyTemp <= 0 {
		c.ProactiveDHWSteadyTemp = defaultProactiveSteadyTemp
	}
	if c.ProactiveDHWDebounce <= 0 {
		c.ProactiveDHWDebounce = defaultProactiveDebounce
	}
	if c.ProactiveDHWCooldown <= 0 {
		c.ProactiveDHWCooldown = defaultProactiveCooldown
	}
	if c.ProactiveDHWBoostTimeout <= 0 {
		c.ProactiveDHWBoostTimeout = defaultBoostTimeout
	}
	if c.ProactiveDHWConfirmHits <= 0 {
		c.ProactiveDHWConfirmHits = defaultBoostConfirmHits
	}
	if c.ProactiveDHWBoostCap <= 0 {
		c.ProactiveDHWBoostCap = defaultBoostCap
	}
	if c.ProactiveDHWBoostMarginUp <= 0 {
		c.ProactiveDHWBoostMarginUp = defaultBoostMarginUp
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

type sensorEntry struct {
	id   string
	name string
}

type settingAnswerMessage struct {
	msg us.Message
	set Setting
}

type tempSample struct {
	at   time.Time
	temp float64
}

func RunForever(ctx context.Context, sheet gs.Client, parser *us.Parser, can us.Client, sensors temp.Client, cfg Config) {
	runForever(ctx, sheet, parser, can, sensors, cfg, nil)
}

func runForever(ctx context.Context, sheet gs.Client, parser *us.Parser, can us.Client, sensors temp.Client, cfg Config, ctrl *Controller) {
	cfg = cfg.withDefaults()
	sortedSensors := sortSensors(cfg.TemperatureSensors)
	sensorNames := make([]string, len(sortedSensors))
	for i, s := range sortedSensors {
		sensorNames[i] = s.name
	}

	var answerMsgs <-chan settingAnswerMessage
	readerDone := make(chan struct{})
	if cfg.UpdateCurrentSettings && can != nil && cfg.CanPollingInterval > 0 {
		ch := make(chan settingAnswerMessage, 100)
		answerMsgs = ch
		go func() {
			defer close(readerDone)
			defer close(ch)
			receiveAnswerMessagesForever(ctx, can, parser, ch, cfg.CanPollingInterval)
		}()
		go func() {
			<-ctx.Done()
			_ = can.Close()
		}()
	} else {
		close(readerDone)
	}

	if cfg.UpdateCurrentSettings {
		log.Println("Updating current settings in sheet from messages")
	}
	if cfg.ApplyDesiredSettings {
		log.Println("Applying changed desired settings from sheet as messages")
	}

	st, err := loadState(cfg.StateFile)
	if err != nil {
		log.Printf("Failed to load state from %s: %v", cfg.StateFile, err)
	}

	r := &runner{
		sheet:           sheet,
		can:             can,
		sensors:         sensors,
		cfg:             cfg,
		ctrl:            ctrl,
		state:           st,
		sortedSensors:   sortedSensors,
		sensorNames:     sensorNames,
		queryIdx:        -1,
		lastSheetValues: make(map[gs.Setting]gs.SettingValues),
	}
	r.recoverStateOnStartup(ctx)
	r.publishStatus()
	r.loop(ctx, answerMsgs)
	<-readerDone
}

type runner struct {
	sheet              gs.Client
	can                us.Client
	sensors            temp.Client
	cfg                Config
	ctrl               *Controller
	state              persistedState
	sortedSensors      []sensorEntry
	sensorNames        []string
	queryIdx           int
	sheetHeaderWritten bool

	lastSheetValues map[gs.Setting]gs.SettingValues
	loSamples       []tempSample
	steadyColdSince time.Time
	boostChargeHits int
	lastErrLog      time.Time
}

func (r *runner) now() time.Time {
	return r.cfg.Now()
}

func (r *runner) emitEvent(now time.Time, event, detail string) {
	if r.cfg.OnEvent == nil {
		return
	}
	r.cfg.OnEvent(now, event, detail)
}

func (r *runner) persistState() {
	if err := saveState(r.cfg.StateFile, r.state); err != nil {
		log.Printf("Failed to save state to %s: %v", r.cfg.StateFile, err)
	}
}

func (r *runner) recoverStateOnStartup(ctx context.Context) {
	now := r.now()
	if r.state.BoostActive {
		log.Printf("Startup recovery: restoring interrupted DHW boost back to %s", r.state.BoostBaseWT)
		r.revertBoost(ctx, false, "startup recovery")
	}
	if r.state.PauseActive {
		if !r.state.PausePermanent && !r.state.PauseUntil.After(now) {
			log.Printf("Startup recovery: pause expired at %v, resuming", r.state.PauseUntil)
			r.resumeLocked(ctx, now, false, "startup-expired")
		} else {
			log.Printf("Startup recovery: keeping active pause (perm=%v, until=%v)", r.state.PausePermanent, r.state.PauseUntil)
			r.writePauseOverridesToSheet(ctx)
			r.syncPauseControlToSheet(ctx, "", false)
		}
	}
}

func (r *runner) loop(ctx context.Context, answerMsgs <-chan settingAnswerMessage) {
	var (
		queryC     <-chan time.Time
		queryStepC <-chan time.Time
		queryStepT *time.Timer

		flushC <-chan time.Time
		flushT *time.Timer

		sheetPollC <-chan time.Time
		sheetLogC  <-chan time.Time
		filesLogC  <-chan time.Time
		controlC   <-chan time.Time
		cmdC       <-chan command
	)

	if r.ctrl != nil {
		cmdC = r.ctrl.cmds
	}

	stopTimer := func(t **time.Timer, c *<-chan time.Time) {
		if *t != nil {
			if !(*t).Stop() {
				select {
				case <-(*t).C:
				default:
				}
			}
			*t = nil
			*c = nil
		}
	}

	armFlush := func() {
		if r.cfg.SheetFlushDelay <= 0 {
			_ = r.sheet.Flush(ctx)
			return
		}
		stopTimer(&flushT, &flushC)
		flushT = time.NewTimer(r.cfg.SheetFlushDelay)
		flushC = flushT.C
	}

	startQueryBatch := func() {
		if r.can == nil {
			r.readTemperatureSensors(ctx)
			_ = r.sheet.Flush(ctx)
			return
		}
		log.Println("Querying current settings")
		if r.cfg.SettingsQueryGap <= 0 {
			for _, s := range ReportedSettings {
				r.sendQuery(ctx, s)
			}
			r.readTemperatureSensors(ctx)
			armFlush()
			return
		}
		r.queryIdx = 0
		r.sendQuery(ctx, ReportedSettings[0])
		r.queryIdx = 1
		stopTimer(&queryStepT, &queryStepC)
		queryStepT = time.NewTimer(r.cfg.SettingsQueryGap)
		queryStepC = queryStepT.C
	}

	if r.cfg.UpdateCurrentSettings && r.cfg.SettingsQueryInterval > 0 {
		t := time.NewTicker(r.cfg.SettingsQueryInterval)
		defer t.Stop()
		queryC = t.C
		startQueryBatch()
	}

	if r.cfg.ApplyDesiredSettings && r.cfg.SheetPollingInterval > 0 {
		t := time.NewTicker(r.cfg.SheetPollingInterval)
		defer t.Stop()
		sheetPollC = t.C
		r.pollDesiredSettings(ctx)
	}

	if r.needsControlLoop() && r.cfg.ControlInterval > 0 {
		t := time.NewTicker(r.cfg.ControlInterval)
		defer t.Stop()
		controlC = t.C
		r.controlTick(ctx)
	}

	var sheetLogDelayT, filesLogDelayT *time.Timer
	var sheetLogTicker, filesLogTicker *time.Ticker
	if r.cfg.UpdateCurrentSettings && r.cfg.LogCurrentSettingsToSheet && r.cfg.SettingsLogToSheetInterval > 0 {
		sheetLogDelayT = time.NewTimer(r.cfg.SettingsLogDelay)
		defer sheetLogDelayT.Stop()
		sheetLogC = sheetLogDelayT.C
	}
	if r.cfg.UpdateCurrentSettings && r.cfg.LogCurrentSettingsToFiles && r.cfg.SettingsLogToFilesInterval > 0 {
		filesLogDelayT = time.NewTimer(r.cfg.SettingsLogDelay)
		defer filesLogDelayT.Stop()
		filesLogC = filesLogDelayT.C
	}

	defer func() {
		stopTimer(&queryStepT, &queryStepC)
		stopTimer(&flushT, &flushC)
		if sheetLogTicker != nil {
			sheetLogTicker.Stop()
		}
		if filesLogTicker != nil {
			filesLogTicker.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return

		case cmd := <-cmdC:
			cmd.reply <- r.handleCommand(ctx, cmd)
			r.publishStatus()

		case m, ok := <-answerMsgs:
			if !ok {
				answerMsgs = nil
				continue
			}
			if r.handleAnswer(ctx, m) {
				armFlush()
			}
			r.publishStatus()

		case <-queryC:
			startQueryBatch()

		case <-queryStepC:
			queryStepT = nil
			queryStepC = nil
			if r.queryIdx >= 0 && r.queryIdx < len(ReportedSettings) {
				r.sendQuery(ctx, ReportedSettings[r.queryIdx])
				r.queryIdx++
				if r.queryIdx < len(ReportedSettings) {
					queryStepT = time.NewTimer(r.cfg.SettingsQueryGap)
					queryStepC = queryStepT.C
				} else {
					r.queryIdx = -1
					r.readTemperatureSensors(ctx)
					armFlush()
				}
			}

		case <-flushC:
			flushT = nil
			flushC = nil
			_ = r.sheet.Flush(ctx)

		case <-sheetPollC:
			stopTimer(&flushT, &flushC)
			_ = r.sheet.Flush(ctx)
			r.pollDesiredSettings(ctx)
			r.publishStatus()

		case <-controlC:
			r.controlTick(ctx)
			r.publishStatus()

		case <-sheetLogC:
			if sheetLogDelayT != nil {
				sheetLogDelayT = nil
				sheetLogTicker = time.NewTicker(r.cfg.SettingsLogToSheetInterval)
				sheetLogC = sheetLogTicker.C
			}
			r.logCurrentSettingsToSheet(ctx)

		case <-filesLogC:
			if filesLogDelayT != nil {
				filesLogDelayT = nil
				filesLogTicker = time.NewTicker(r.cfg.SettingsLogToFilesInterval)
				filesLogC = filesLogTicker.C
			}
			r.logCurrentSettingsToFiles()
		}
	}
}

func (r *runner) needsControlLoop() bool {
	return r.ctrl != nil ||
		r.cfg.StateFile != "" ||
		len(r.cfg.PauseTimeRanges) > 0 ||
		r.cfg.ProactiveDHWEnabled ||
		r.cfg.EnableSheetControls
}

func (r *runner) handleCommand(ctx context.Context, cmd command) error {
	now := r.now()
	switch cmd.kind {
	case cmdPauseFor:
		return r.startPause(ctx, now, cmd.duration, false, false, true, "manual")
	case cmdPausePermanent:
		return r.startPause(ctx, now, 0, true, false, true, "manual")
	case cmdResume:
		return r.resumeLocked(ctx, now, true, "manual")
	case cmdSetAutoPause:
		r.setAutoPause(ctx, now, cmd.enabled, true, "manual")
		return nil
	case cmdTriggerBoost:
		return r.triggerManualBoost(ctx, now)
	default:
		return fmt.Errorf("unknown command kind: %d", cmd.kind)
	}
}

func (r *runner) controlTick(ctx context.Context) {
	now := r.now()

	// Expire timed pauses independently of Google Sheet polling.
	if r.state.PauseActive && !r.state.PausePermanent && !r.state.PauseUntil.After(now) {
		inSched, rem := r.currentScheduledPause(now)
		if inSched && r.state.PauseScheduled {
			log.Printf("Extending scheduled pause by %v", rem)
			r.state.PauseUntil = now.Add(rem)
			r.persistState()
			r.writePauseOverridesToSheet(ctx)
			r.syncPauseControlToSheet(ctx, "", false)
		} else {
			log.Printf("Pause expired at %v; resuming", r.state.PauseUntil)
			_ = r.resumeLocked(ctx, now, false, "timer")
		}
	} else if !r.state.PauseActive {
		if inSched, rem := r.currentScheduledPause(now); inSched {
			log.Printf("Entering scheduled pause for %v", rem)
			_ = r.startPause(ctx, now, rem, false, true, false, "auto")
		}
	}

	r.evaluateBoostGuard(ctx, now)
	r.evaluateProactiveDHW(ctx, now, false)
}

func (r *runner) currentScheduledPause(now time.Time) (bool, time.Duration) {
	if !r.state.AutoPauseEnabled || len(r.cfg.PauseTimeRanges) == 0 {
		return false, 0
	}
	if !r.state.SkipSchedUntil.IsZero() && now.Before(r.state.SkipSchedUntil) {
		return false, 0
	}
	return r.cfg.PauseTimeRanges.Contains(now)
}

func (r *runner) startPause(ctx context.Context, now time.Time, d time.Duration, permanent, scheduled, syncWant bool, source string) error {
	// If a boost is active, clear it before entering standby so water_temp returns to base.
	if r.state.BoostActive {
		r.revertBoost(ctx, false, "pause")
	}

	if !r.state.PauseActive {
		r.state.SavedHeatingProg = r.currentBaseProgram(gs.HeatingProgram)
		r.state.SavedWaterProg = r.currentBaseProgram(gs.WaterProgram)
	}
	r.state.PauseActive = true
	r.state.PausePermanent = permanent
	r.state.PauseScheduled = scheduled
	if permanent {
		r.state.PauseUntil = time.Time{}
		r.state.PauseDuration = ""
	} else {
		r.state.PauseUntil = now.Add(d)
		r.state.PauseDuration = d.String()
	}
	if !scheduled {
		// Manual pause supersedes any skip window.
		r.state.SkipSchedUntil = time.Time{}
	}
	r.persistState()

	if r.can != nil {
		if err := r.sendSettingValue(ctx, HeatingProgram, ProgramStandby); err != nil {
			log.Printf("Failed to send heating standby: %v", err)
		}
		if err := r.sendSettingValue(ctx, WaterProgram, ProgramStandby); err != nil {
			log.Printf("Failed to send water standby: %v", err)
		}
	}

	r.writePauseOverridesToSheet(ctx)
	wantToken := ""
	writeWant := syncWant
	if syncWant {
		if permanent {
			wantToken = "aus"
		} else {
			wantToken = formatShortDuration(d)
		}
	} else if scheduled {
		wantToken = "auto"
		writeWant = true
	}
	r.syncPauseControlToSheet(ctx, wantToken, writeWant)
	if permanent {
		r.emitEvent(now, "pause", source+":permanent")
	} else if scheduled {
		r.emitEvent(now, "pause", source+":"+r.state.PauseUntil.Local().Format("15:04"))
	} else {
		r.emitEvent(now, "pause", source+":"+formatShortDuration(d))
	}
	return nil
}

func (r *runner) resumeLocked(ctx context.Context, now time.Time, manual bool, source string) error {
	hp := r.state.SavedHeatingProg
	if hp == "" {
		hp = r.currentBaseProgram(gs.HeatingProgram)
	}
	wp := r.state.SavedWaterProg
	if wp == "" {
		wp = r.currentBaseProgram(gs.WaterProgram)
	}

	if r.can != nil {
		var firstErr error
		if err := r.sendSettingValue(ctx, HeatingProgram, hp); err != nil {
			log.Printf("Failed to restore heating program %s: %v", hp, err)
			firstErr = err
		}
		if err := r.sendSettingValue(ctx, WaterProgram, wp); err != nil {
			log.Printf("Failed to restore water program %s: %v", wp, err)
			if firstErr == nil {
				firstErr = err
			}
		}
		if firstErr != nil {
			return firstErr
		}
	}

	if manual {
		if inSched, rem := r.cfg.PauseTimeRanges.Contains(now); inSched && r.state.AutoPauseEnabled {
			r.state.SkipSchedUntil = now.Add(rem)
			log.Printf("Manual resume during scheduled pause; skipping schedule until %s", r.state.SkipSchedUntil.Local().Format("15:04"))
		}
	}

	r.state.PauseActive = false
	r.state.PauseScheduled = false
	r.state.PausePermanent = false
	r.state.PauseUntil = time.Time{}
	r.state.PauseDuration = ""
	r.state.SavedHeatingProg = ""
	r.state.SavedWaterProg = ""
	r.persistState()

	r.clearPauseOverridesOnSheet(ctx, hp, wp)
	r.syncPauseControlToSheet(ctx, "ein", true)
	r.emitEvent(now, "resume", source)
	return nil
}

func (r *runner) setAutoPause(ctx context.Context, now time.Time, enabled, syncWant bool, source string) {
	r.state.AutoPauseEnabled = enabled
	if !enabled {
		r.state.SkipSchedUntil = time.Time{}
	}
	r.persistState()
	r.syncAutoPauseControlToSheet(ctx, syncWant)
	if enabled {
		r.emitEvent(now, "auto_pause", source+":on")
	} else {
		r.emitEvent(now, "auto_pause", source+":off")
	}

	if !enabled && r.state.PauseActive && r.state.PauseScheduled {
		_ = r.resumeLocked(ctx, now, false, "auto-off")
		return
	}
	if enabled && !r.state.PauseActive {
		if inSched, rem := r.currentScheduledPause(now); inSched {
			_ = r.startPause(ctx, now, rem, false, true, false, "auto")
		}
	}
}

func (r *runner) currentBaseProgram(s gs.Setting) string {
	if vs, ok := r.lastSheetValues[s]; ok && vs.Want != "" && vs.Want != ProgramStandby {
		return vs.Want
	}
	if v, ok := r.sheet.LatestValue(s); ok && v != "" && v != ProgramStandby {
		return v
	}
	return ProgramConstant
}

func (r *runner) currentBaseWaterTemp() (float64, string, bool) {
	if vs, ok := r.lastSheetValues[gs.DesiredWaterTemp]; ok && vs.Want != "" {
		if f, err := strconv.ParseFloat(vs.Want, 64); err == nil {
			return f, formatTempIntOrTrim(f), true
		}
	}
	if v, ok := r.sheet.LatestValue(gs.DesiredWaterTemp); ok && v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f, formatTempIntOrTrim(f), true
		}
	}
	return 0, "", false
}

func (r *runner) latestFloat(s gs.Setting) (float64, bool) {
	v, ok := r.sheet.LatestValue(s)
	if !ok || v == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func (r *runner) isEVUBlocked(baseWT float64) bool {
	if r.state.PauseActive {
		return false
	}
	if wp, ok := r.sheet.LatestValue(gs.WaterProgram); ok && wp != "" && wp != WaterProgramConstant {
		return false
	}
	rwt, okR := r.latestFloat(gs.Setting("resulting_water_temp"))
	if !okR {
		return false
	}
	wt, okW := r.latestFloat(gs.DesiredWaterTemp)
	if !okW {
		wt = baseWT
	}
	if r.state.BoostActive {
		// Ignore a transient lag where rwt is still sitting at baseWT while the
		// controller processes the boost target.
		return rwt < baseWT-1.0
	}
	return math.Abs(rwt-wt) >= 0.5
}

func (r *runner) isDHWCharging() bool {
	dht, ok := r.latestFloat(gs.Setting("desired_heater_temp"))
	return ok && dht >= dhwChargingHeaterThreshold
}

func (r *runner) triggerManualBoost(ctx context.Context, now time.Time) error {
	if r.state.PauseActive {
		return fmt.Errorf("cannot boost while paused")
	}
	if r.state.BoostActive {
		return nil
	}
	if wp, ok := r.sheet.LatestValue(gs.WaterProgram); ok && wp != "" && wp != WaterProgramConstant {
		return fmt.Errorf("water program is %q, expected %q", wp, WaterProgramConstant)
	}
	baseWT, baseStr, ok := r.currentBaseWaterTemp()
	if !ok {
		return fmt.Errorf("current base water temp unavailable")
	}
	if baseWT < r.cfg.ProactiveDHWMinWaterTemp || baseWT >= triggerWaterTempCelsiusBoth {
		return fmt.Errorf("water temp %.1f°C outside boost range (%.0f–%d°C)",
			baseWT, r.cfg.ProactiveDHWMinWaterTemp, triggerWaterTempCelsiusBoth-1)
	}
	if r.isEVUBlocked(baseWT) {
		return fmt.Errorf("blocked by EVU/defrost (resulting_water_temp != water_temp)")
	}
	if r.isDHWCharging() {
		return nil
	}
	return r.startBoost(ctx, now, baseWT, baseStr, "manual")
}

func (r *runner) startBoost(ctx context.Context, now time.Time, baseWT float64, baseStr, reason string) error {
	up, _ := r.latestFloat(gs.ActualWaterTempHigher)
	target := math.Max(baseWT+5.0, math.Ceil(up+r.cfg.ProactiveDHWBoostMarginUp))
	if target > r.cfg.ProactiveDHWBoostCap {
		target = r.cfg.ProactiveDHWBoostCap
	}
	if target <= baseWT {
		return fmt.Errorf("computed boost target %.1f°C does not exceed base %.1f°C", target, baseWT)
	}
	targetStr := formatTempIntOrTrim(target)

	log.Printf("Starting DHW short boost (%s): base=%s -> target=%s (up=%.1f)", reason, baseStr, targetStr, up)
	r.state.BoostActive = true
	r.state.BoostBaseWT = baseStr
	r.state.BoostTargetWT = targetStr
	r.state.BoostStartedAt = now
	r.boostChargeHits = 0
	r.steadyColdSince = time.Time{}
	r.persistState()

	if r.can != nil {
		if err := r.sendSettingValue(ctx, SettableDesiredWaterTemp, targetStr); err != nil {
			log.Printf("Failed to send boost water temp %s: %v", targetStr, err)
			r.state.BoostActive = false
			r.state.BoostBaseWT = ""
			r.state.BoostTargetWT = ""
			r.state.BoostStartedAt = time.Time{}
			r.persistState()
			return err
		}
	}

	r.writeBoostOverrideToSheet(ctx, targetStr)
	r.emitEvent(now, "boost_start", fmt.Sprintf("%s target=%s base=%s", reason, targetStr, baseStr))
	return nil
}

func (r *runner) revertBoost(ctx context.Context, consumeCooldown bool, reason string) {
	if !r.state.BoostActive {
		return
	}
	baseStr := r.state.BoostBaseWT
	if baseStr == "" {
		_, b, ok := r.currentBaseWaterTemp()
		if ok {
			baseStr = b
		} else {
			baseStr = reducedWaterTempCelsius
		}
	}
	log.Printf("Ending DHW short boost (%s): restoring %s (cooldown=%v)", reason, baseStr, consumeCooldown)

	if r.can != nil {
		if err := r.sendSettingValue(ctx, SettableDesiredWaterTemp, baseStr); err != nil {
			log.Printf("Failed to restore water temp %s: %v (will retry)", baseStr, err)
			return
		}
	}

	now := r.now()
	r.state.BoostActive = false
	r.state.BoostBaseWT = ""
	r.state.BoostTargetWT = ""
	r.state.BoostStartedAt = time.Time{}
	if consumeCooldown {
		r.state.LastBoostDone = now
	}
	r.boostChargeHits = 0
	r.persistState()

	r.clearBoostOverrideOnSheet(ctx, baseStr)
	if consumeCooldown {
		r.emitEvent(now, "boost_done", fmt.Sprintf("%s base=%s", reason, baseStr))
	} else {
		r.emitEvent(now, "boost_abort", fmt.Sprintf("%s base=%s", reason, baseStr))
	}
}

func (r *runner) evaluateBoostGuard(ctx context.Context, now time.Time) {
	if !r.state.BoostActive {
		return
	}
	baseWT, err := strconv.ParseFloat(r.state.BoostBaseWT, 64)
	if err == nil && r.boostChargeHits == 0 && r.isEVUBlocked(baseWT) && now.Sub(r.state.BoostStartedAt) >= 2*time.Minute {
		r.revertBoost(ctx, false, "EVU/defrost block")
		return
	}
	if !r.state.BoostStartedAt.IsZero() && now.Sub(r.state.BoostStartedAt) >= r.cfg.ProactiveDHWBoostTimeout {
		r.revertBoost(ctx, false, "timeout before charge confirmed")
	}
}

func (r *runner) recordLowerWaterSample(now time.Time, tempC float64) {
	r.loSamples = append(r.loSamples, tempSample{at: now, temp: tempC})
	cutoff := now.Add(-(r.cfg.ProactiveDHWFastWindow + 4*time.Minute))
	keep := 0
	for keep < len(r.loSamples) && r.loSamples[keep].at.Before(cutoff) {
		keep++
	}
	if keep > 0 {
		r.loSamples = append([]tempSample(nil), r.loSamples[keep:]...)
	}
}

func (r *runner) maxLowerTempBefore(now time.Time, window time.Duration) (float64, bool) {
	start := now.Add(-window)
	found := false
	maxT := 0.0
	for _, s := range r.loSamples {
		if !s.at.Before(start) && s.at.Before(now) {
			if !found || s.temp > maxT {
				maxT = s.temp
				found = true
			}
		}
	}
	return maxT, found
}

func (r *runner) evaluateProactiveDHW(ctx context.Context, now time.Time, fromNewSample bool) {
	if !r.cfg.ProactiveDHWEnabled || r.state.PauseActive || r.state.BoostActive || r.can == nil {
		r.steadyColdSince = time.Time{}
		return
	}
	wp, okWP := r.sheet.LatestValue(gs.WaterProgram)
	if !okWP || wp != WaterProgramConstant {
		r.steadyColdSince = time.Time{}
		return
	}
	baseWT, baseStr, okBase := r.currentBaseWaterTemp()
	if !okBase || baseWT < r.cfg.ProactiveDHWMinWaterTemp || baseWT >= triggerWaterTempCelsiusBoth {
		r.steadyColdSince = time.Time{}
		return
	}
	if inHours, _ := r.cfg.ProactiveDHWHours.Contains(now); !inHours {
		r.steadyColdSince = time.Time{}
		return
	}
	if r.isDHWCharging() || r.isEVUBlocked(baseWT) {
		r.steadyColdSince = time.Time{}
		return
	}
	if !r.state.LastBoostDone.IsZero() && now.Sub(r.state.LastBoostDone) < r.cfg.ProactiveDHWCooldown {
		return
	}

	lo, okLo := r.latestFloat(gs.ActualWaterTempLower)
	if !okLo {
		return
	}

	// Fast path: rapid cold-water drop at the lower sensor indicates a shower in progress.
	if fromNewSample && lo < r.cfg.ProactiveDHWFastTemp {
		if prevMax, ok := r.maxLowerTempBefore(now, r.cfg.ProactiveDHWFastWindow); ok && prevMax-lo >= r.cfg.ProactiveDHWFastDrop {
			reason := fmt.Sprintf("fast drop %.1f->%.1f°C", prevMax, lo)
			_ = r.startBoost(ctx, now, baseWT, baseStr, reason)
			return
		}
	}

	// Steady fallback: catches a tank left cold after an EVU block or missed drop.
	if lo < r.cfg.ProactiveDHWSteadyTemp {
		if r.steadyColdSince.IsZero() {
			r.steadyColdSince = now
		} else if now.Sub(r.steadyColdSince) >= r.cfg.ProactiveDHWDebounce {
			reason := fmt.Sprintf("steady lo=%.1f°C for %v", lo, now.Sub(r.steadyColdSince).Round(time.Second))
			_ = r.startBoost(ctx, now, baseWT, baseStr, reason)
		}
	} else {
		r.steadyColdSince = time.Time{}
	}
}

func (r *runner) sendSettingValue(ctx context.Context, s Setting, value string) error {
	f, err := s.MakeUpdateFrame(gs.SettingValues{Setting: s.SheetSetting, Want: value})
	if err != nil {
		return err
	}
	r.sheet.InvalidateSettingValue(s.SheetSetting)
	log.Printf("Sending CAN frame %v", f)
	return r.can.TransmitFrame(ctx, f)
}

func (r *runner) writePauseOverridesToSheet(ctx context.Context) {
	note := "Pause"
	if !r.state.PausePermanent && !r.state.PauseUntil.IsZero() {
		if r.state.PauseScheduled {
			note = "Auto bis " + r.state.PauseUntil.Local().Format("15:04")
		} else {
			note = "Pause bis " + r.state.PauseUntil.Local().Format("15:04")
		}
	}
	for _, s := range []gs.Setting{gs.HeatingProgram, gs.WaterProgram} {
		_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: s, Facet: gs.Sent, Value: ProgramStandby})
		have, ok := r.sheet.LatestValue(s)
		if !ok || have == "" {
			have = ProgramStandby
		}
		_ = r.sheet.Write(ctx, fmt.Sprintf("%s_%s", s, gs.HaveWithDate), [][]interface{}{{have, note}})
	}
}

func (r *runner) clearPauseOverridesOnSheet(ctx context.Context, hp, wp string) {
	for s, restored := range map[gs.Setting]string{
		gs.HeatingProgram: hp,
		gs.WaterProgram:   wp,
	} {
		have, ok := r.sheet.LatestValue(s)
		sent := restored + ">"
		if ok && have == restored {
			sent = restored
		}
		if !ok || have == "" {
			have = restored
		}
		_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: s, Facet: gs.Sent, Value: sent})
		_ = r.sheet.Write(ctx, fmt.Sprintf("%s_%s", s, gs.HaveWithDate), [][]interface{}{{have, ""}})
		r.sheet.InvalidateSettingValue(s)
	}
}

func (r *runner) writeBoostOverrideToSheet(ctx context.Context, targetStr string) {
	_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: gs.DesiredWaterTemp, Facet: gs.Sent, Value: targetStr})
	have, ok := r.sheet.LatestValue(gs.DesiredWaterTemp)
	if !ok || have == "" {
		have = targetStr
	}
	_ = r.sheet.Write(ctx, fmt.Sprintf("%s_%s", gs.DesiredWaterTemp, gs.HaveWithDate), [][]interface{}{{have, "Nachladen"}})
}

func (r *runner) clearBoostOverrideOnSheet(ctx context.Context, baseStr string) {
	have, ok := r.sheet.LatestValue(gs.DesiredWaterTemp)
	sent := baseStr + ">"
	if ok && have == baseStr {
		sent = baseStr
	}
	if !ok || have == "" {
		have = baseStr
	}
	_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: gs.DesiredWaterTemp, Facet: gs.Sent, Value: sent})
	_ = r.sheet.Write(ctx, fmt.Sprintf("%s_%s", gs.DesiredWaterTemp, gs.HaveWithDate), [][]interface{}{{have, ""}})
	r.sheet.InvalidateSettingValue(gs.DesiredWaterTemp)
}

func (r *runner) syncPauseControlToSheet(ctx context.Context, wantToken string, writeWant bool) {
	if !r.cfg.EnableSheetControls {
		return
	}
	have := "ein"
	note := ""
	if r.state.PauseActive {
		if r.state.PausePermanent {
			have = "aus"
			note = "Dauer-Aus"
		} else {
			hhmm := r.state.PauseUntil.Local().Format("15:04")
			have = hhmm
			if r.state.PauseScheduled {
				note = "Auto bis " + hhmm
			} else {
				note = "Pause bis " + hhmm
			}
		}
	}
	if writeWant && wantToken != "" {
		_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlPause, Facet: gs.Want, Value: wantToken})
		_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlPause, Facet: gs.Sent, Value: wantToken})
	}
	_ = r.sheet.Write(ctx, fmt.Sprintf("%s_%s", ControlPause, gs.HaveWithDate), [][]interface{}{{have, note}})
}

func (r *runner) syncAutoPauseControlToSheet(ctx context.Context, writeWant bool) {
	if !r.cfg.EnableSheetControls {
		return
	}
	val := "aus"
	note := ""
	if r.state.AutoPauseEnabled {
		val = "an"
		note = r.cfg.PauseTimeRanges.String()
	}
	if writeWant {
		_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlAutoPause, Facet: gs.Want, Value: val})
		_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlAutoPause, Facet: gs.Sent, Value: val})
	}
	_ = r.sheet.Write(ctx, fmt.Sprintf("%s_%s", ControlAutoPause, gs.HaveWithDate), [][]interface{}{{val, note}})
}

func (r *runner) publishStatus() {
	if r.ctrl == nil {
		return
	}
	latest := r.sheet.LatestValues()
	baseWT, _, hasBase := r.currentBaseWaterTemp()
	proactiveArmed := r.cfg.ProactiveDHWEnabled &&
		!r.state.PauseActive &&
		latest[gs.WaterProgram] == WaterProgramConstant &&
		hasBase && baseWT >= r.cfg.ProactiveDHWMinWaterTemp && baseWT < triggerWaterTempCelsiusBoth

	var dur time.Duration
	if r.state.PauseDuration != "" {
		dur, _ = time.ParseDuration(r.state.PauseDuration)
	}

	r.ctrl.setStatus(Status{
		UpdatedAt:         r.now(),
		PauseActive:       r.state.PauseActive,
		PauseScheduled:    r.state.PauseScheduled,
		PausePermanent:    r.state.PausePermanent,
		PauseUntil:        r.state.PauseUntil,
		PauseDuration:     dur,
		AutoPauseEnabled:  r.state.AutoPauseEnabled,
		PauseTimeRanges:   r.cfg.PauseTimeRanges,
		ProactiveDHWArmed: proactiveArmed,
		BoostActive:       r.state.BoostActive,
		BoostBaseWT:       r.state.BoostBaseWT,
		BoostTargetWT:     r.state.BoostTargetWT,
		DHWCharging:       !r.state.PauseActive && r.isDHWCharging(),
		EVUBlocked:        !r.state.PauseActive && hasBase && r.isEVUBlocked(baseWT),
		HeatingProgram:    latest[gs.HeatingProgram],
		WaterProgram:      latest[gs.WaterProgram],
		RoomTemp:          latest[gs.DesiredHeatingTemp],
		WaterTemp:         latest[gs.DesiredWaterTemp],
		ResultingWT:       latest[gs.Setting("resulting_water_temp")],
		ActualWaterUp:     latest[gs.ActualWaterTempHigher],
		ActualWaterLo:     latest[gs.ActualWaterTempLower],
		DesiredHeater:     latest[gs.Setting("desired_heater_temp")],
		Modulation:        latest[gs.Setting("modulation")],
	})
}

func (r *runner) sendQuery(ctx context.Context, s Setting) {
	f, err := us.BuildFrame(us.IsQuery, s.valueId, nil)
	if err != nil {
		log.Printf("Failed to create query frame for %v: %v\n", s.valueId, err)
		return
	}
	log.Printf("Sending CAN frame %v\n", f)
	if err := r.can.TransmitFrame(ctx, f); err != nil {
		log.Printf("Failed to send frame: %v: %v\n", f, err)
	}
}

func (r *runner) readTemperatureSensors(ctx context.Context) {
	if r.sensors == nil || len(r.sortedSensors) == 0 {
		return
	}
	log.Println("Querying current sensor readings")
	for _, s := range r.sortedSensors {
		log.Printf("Reading sensor %v: %v\n", s.name, s.id)
		t, err := r.sensors.ReadTemp(s.id)
		if err != nil {
			log.Printf("Failed to read sensor %v: %v\n", s.id, err)
			continue
		}
		fv := gs.FacetValue{Setting: gs.Setting(s.name), Facet: gs.Have, Value: fmt.Sprintf("%v", t)}
		r.sheet.RefreshFluctuatingHaveValue(ctx, fv)
	}
}

func (r *runner) handleAnswer(ctx context.Context, m settingAnswerMessage) bool {
	v, ok := m.set.ParseMessage(m.msg)
	if !ok {
		return false
	}
	s := m.set.SheetSetting
	fv := gs.FacetValue{Setting: s, Facet: gs.Have, Value: v}
	if m.set.isStable {
		r.sheet.RefreshFacetValue(ctx, fv)
	} else {
		r.sheet.RefreshFluctuatingHaveValue(ctx, fv)
	}

	now := r.now()
	switch s {
	case gs.ActualWaterTempLower:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			r.recordLowerWaterSample(now, f)
			r.evaluateProactiveDHW(ctx, now, true)
		}
	case gs.Setting("desired_heater_temp"):
		if r.state.BoostActive {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				if f >= dhwChargingHeaterThreshold {
					r.boostChargeHits++
					if r.boostChargeHits >= r.cfg.ProactiveDHWConfirmHits {
						r.revertBoost(ctx, true, "charging confirmed")
					}
				} else {
					r.boostChargeHits = 0
				}
			}
		}
	case gs.Setting("resulting_water_temp"):
		r.evaluateBoostGuard(ctx, now)
	}
	return true
}

func (r *runner) pollDesiredSettings(ctx context.Context) {
	keys := make([]gs.Setting, len(PushedSettings))
	for i, s := range PushedSettings {
		keys[i] = s.SheetSetting
	}
	values, err := r.sheet.ReadSettings(ctx, keys)
	if err != nil {
		return
	}
	for k, v := range values {
		r.lastSheetValues[k] = v
	}

	if r.cfg.EnableSheetControls {
		r.pollSheetControls(ctx)
	}

	if r.cfg.ApplyAutomaticSettings {
		r.applyAutomaticWaterTemperatureSetting(ctx, values)
	}
	r.applyDesiredSettings(ctx, values)
}

func (r *runner) pollSheetControls(ctx context.Context) {
	ctrlVals, err := r.sheet.ReadSettings(ctx, []gs.Setting{ControlPause, ControlAutoPause})
	if err != nil {
		if r.now().Sub(r.lastErrLog) >= 10*time.Minute {
			log.Printf("Sheet control ranges unavailable (continuing): %v", err)
			r.lastErrLog = r.now()
		}
		return
	}
	now := r.now()

	if ap, ok := ctrlVals[ControlAutoPause]; ok {
		want := strings.TrimSpace(ap.Want)
		sent := strings.TrimSpace(ap.Sent)
		if want != "" && want != sent && sent != want+"?" {
			if enabled, valid := parseSheetBool(want); valid {
				_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlAutoPause, Facet: gs.Sent, Value: want})
				r.setAutoPause(ctx, now, enabled, false, "sheet")
			} else {
				log.Printf("Ignoring invalid auto_pause want value %q", want)
				_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlAutoPause, Facet: gs.Sent, Value: want + "?"})
			}
		}
	}

	if pv, ok := ctrlVals[ControlPause]; ok {
		want := strings.TrimSpace(pv.Want)
		sent := strings.TrimSpace(pv.Sent)
		if want != "" && want != sent && sent != want+"?" {
			switch strings.ToLower(want) {
			case "ein", "an", "on", "resume":
				_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlPause, Facet: gs.Sent, Value: want})
				_ = r.resumeLocked(ctx, now, true, "sheet")
			case "aus", "stop", "pause":
				_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlPause, Facet: gs.Sent, Value: want})
				_ = r.startPause(ctx, now, 0, true, false, false, "sheet")
			default:
				if d, err := time.ParseDuration(strings.ToLower(want)); err == nil && d > 0 {
					_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlPause, Facet: gs.Sent, Value: want})
					_ = r.startPause(ctx, now, d, false, false, false, "sheet")
				} else {
					log.Printf("Ignoring invalid pause want value %q", want)
					_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: ControlPause, Facet: gs.Sent, Value: want + "?"})
				}
			}
		}
	}
}

func (r *runner) isOverridden(s gs.Setting) bool {
	if r.state.PauseActive && (s == gs.HeatingProgram || s == gs.WaterProgram) {
		return true
	}
	if r.state.BoostActive && s == gs.DesiredWaterTemp {
		return true
	}
	return false
}

func (r *runner) applyDesiredSettings(ctx context.Context, values map[gs.Setting]gs.SettingValues) {
	log.Println("Polling for changed desired settings")
	for _, s := range PushedSettings {
		if r.isOverridden(s.SheetSetting) {
			continue
		}
		vs := values[s.SheetSetting]
		if vs.Want != vs.Have {
			if vs.Want == vs.Sent {
				log.Printf("Picking up value changed externally: %v\n", vs)
				_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: s.SheetSetting, Facet: gs.Want, Value: vs.Have})
				_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: s.SheetSetting, Facet: gs.Sent, Value: vs.Have})
			} else if vs.Sent != vs.Want+">" {
				_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: s.SheetSetting, Facet: gs.Sent, Value: vs.Want})
				if r.can != nil {
					r.applyDesiredSetting(ctx, s, vs)
				} else {
					log.Printf("CAN bus disabled. Ignoring changed desired setting %v\n", vs)
				}
			}
		} else if vs.Sent != vs.Have {
			_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: s.SheetSetting, Facet: gs.Sent, Value: vs.Have})
		}
	}
}

func (r *runner) applyDesiredSetting(ctx context.Context, s Setting, vs gs.SettingValues) {
	log.Printf("Applying desired setting %v\n", vs)
	f, err := s.MakeUpdateFrame(vs)
	if err != nil {
		log.Printf("Failed to create update frame for %v: %v\n", vs, err)
		return
	}
	r.sheet.InvalidateSettingValue(s.SheetSetting)

	log.Printf("Sending CAN frame %v\n", f)
	if err := r.can.TransmitFrame(ctx, f); err != nil {
		log.Printf("Failed to send frame: %v: %v\n", f, err)
	}
	_ = r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: s.SheetSetting, Facet: gs.Sent, Value: vs.Want + ">"})
}

const (
	triggerWaterTempCelsiusBoth = 60
	triggerWaterTempCelsiusOne  = 62
	reducedWaterTempCelsius     = "50"
)

func (r *runner) applyAutomaticWaterTemperatureSetting(ctx context.Context, values map[gs.Setting]gs.SettingValues) {
	if r.state.PauseActive || r.state.BoostActive {
		return
	}
	log.Println("Polling for automatic water temperature adjustments")

	if isWaterTempAtLeast(triggerWaterTempCelsiusBoth, r.sheet) >= 2 {
		log.Printf("Both water temps have reached limit of %v\n", triggerWaterTempCelsiusBoth)
	} else if isWaterTempAtLeast(triggerWaterTempCelsiusOne, r.sheet) >= 1 {
		log.Printf("One water temp has reached limit of %v\n", triggerWaterTempCelsiusOne)
	} else {
		return
	}

	wp := values[gs.WaterProgram]
	if wp.Want != WaterProgramConstant {
		log.Printf("Water program is not set to constant, but %v\n", wp.Want)
		return
	}

	wt := values[gs.DesiredWaterTemp]
	celsius, err := strconv.ParseFloat(wt.Want, 32)
	if err != nil {
		log.Printf("Failed to parse desired water temp: %v\n", wt.Want)
	} else if celsius < triggerWaterTempCelsiusBoth {
		log.Printf("Water temp is already set to %v\n", wt.Want)
		return
	}

	log.Printf("Reducing water temp from %v to %v\n", wt.Want, reducedWaterTempCelsius)
	if err := r.sheet.WriteFacetValue(ctx, gs.FacetValue{Setting: gs.DesiredWaterTemp, Facet: gs.Want, Value: reducedWaterTempCelsius}); err == nil {
		wt.Want = reducedWaterTempCelsius
		values[gs.DesiredWaterTemp] = wt
	}
}

func isWaterTempAtLeast(desiredCelsius float64, sheet gs.Client) int {
	n := 0
	for _, s := range []gs.Setting{gs.ActualWaterTempHigher, gs.ActualWaterTempLower} {
		v, ok := sheet.LatestValue(s)
		if !ok {
			log.Printf("Failed to obtain water temp: %v\n", s)
			continue
		}
		celsius, err := strconv.ParseFloat(v, 32)
		if err != nil {
			log.Printf("Failed to parse water temp: %v: %v\n", s, v)
			continue
		}
		if celsius < desiredCelsius {
			continue
		}
		n++
	}
	return n
}

func parseSheetBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "an", "on", "true", "1", "ja", "ein":
		return true, true
	case "aus", "off", "false", "0", "nein":
		return false, true
	default:
		return false, false
	}
}

func formatTempIntOrTrim(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func formatShortDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return d.String()
}

func (r *runner) logCurrentSettingsToSheet(ctx context.Context) {
	log.Println("Logging current settings to sheet")
	header := []interface{}{"Timestamp"}
	row := []interface{}{gs.FormatTimestamp(r.now())}
	appendValuesToLogRow(r.sheet, r.sensorNames, &header, &row)
	if !r.sheetHeaderWritten {
		if err := r.sheet.Write(ctx, "Log!A1", [][]interface{}{header}); err == nil {
			r.sheetHeaderWritten = true
		}
	}
	_ = r.sheet.AppendOverwritingRows(ctx, "Log!A1", [][]interface{}{row})
}

func (r *runner) logCurrentSettingsToFiles() {
	ts := r.now()
	if r.cfg.OnReadings != nil {
		log.Println("Logging current settings to sink")
		var header, row []interface{}
		appendValuesToLogRow(r.sheet, r.sensorNames, &header, &row)
		if err := r.cfg.OnReadings(ts, header, row); err != nil {
			log.Printf("Failed to log row: %v\n", err)
		}
		return
	}
	if r.cfg.LogStore.Dir == "" {
		return
	}
	log.Println("Logging current settings to file")
	header := []interface{}{"Timestamp"}
	row := []interface{}{logfiles.FormatTimestamp(ts)}
	appendValuesToLogRow(r.sheet, r.sensorNames, &header, &row)
	if err := r.cfg.LogStore.Write(ts, header, row); err != nil {
		log.Printf("Failed to log row: %v\n", err)
	}
}

func appendValuesToLogRow(sheet gs.Client, sensorNames []string, header, row *[]interface{}) {
	latest := sheet.LatestValues()
	for _, s := range ReportedSettings {
		*header = append(*header, s.SheetSetting)
		*row = append(*row, latest[s.SheetSetting])
	}
	for _, name := range sensorNames {
		*header = append(*header, name)
		*row = append(*row, latest[gs.Setting(name)])
	}
}

func sortSensors(sensors map[string]string) []sensorEntry {
	entries := make([]sensorEntry, 0, len(sensors))
	for id, name := range sensors {
		entries = append(entries, sensorEntry{id: id, name: name})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].name != entries[j].name {
			return entries[i].name < entries[j].name
		}
		return entries[i].id < entries[j].id
	})
	return entries
}

func receiveAnswerMessagesForever(ctx context.Context, recv us.Client, parser *us.Parser,
	out chan<- settingAnswerMessage, retryInterval time.Duration,
) {
	first := true
	for {
		if ctx.Err() != nil {
			return
		}
		if !first {
			select {
			case <-ctx.Done():
				return
			case <-time.After(retryInterval):
			}
			if err := recv.Reconnect(ctx); err != nil {
				log.Printf("Failed to reconnect CAN bus: %v\n", err)
				continue
			}
		}
		first = false
		log.Println("Polling CAN frames")
		for recv.Receive() {
			f := recv.Frame()
			m, err := parser.ParseFrame(f)
			if err != nil {
				log.Printf("Parse error: %v for %v\n", err, f)
				continue
			}
			if m == nil || m.Type != us.IsAnswer || m.Id.Unknown() || m.Type.Unknown() {
				continue
			}
			for _, s := range ReportedSettings {
				if m.Id == s.valueId {
					select {
					case out <- settingAnswerMessage{msg: *m, set: s}:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}
}
