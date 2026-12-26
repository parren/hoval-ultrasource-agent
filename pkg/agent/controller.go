package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	gs "github.com/parren/hoval-ultrasource-agent/pkg/googlesheet"
	temp "github.com/parren/hoval-ultrasource-agent/pkg/temperature"
	us "github.com/parren/hoval-ultrasource-agent/pkg/ultrasource"
)

const (
	ControlPause     gs.Setting = "pause"
	ControlAutoPause gs.Setting = "auto_pause"

	ProgramConstant = "konstant"
	ProgramStandby  = "standby"
)

type Status struct {
	UpdatedAt time.Time

	PauseActive    bool
	PauseScheduled bool
	PausePermanent bool
	PauseUntil     time.Time
	PauseDuration  time.Duration

	AutoPauseEnabled bool
	PauseTimeRanges  TimeRanges

	ProactiveDHWArmed bool
	BoostActive       bool
	BoostBaseWT       string
	BoostTargetWT     string
	DHWCharging       bool
	EVUBlocked        bool

	HeatingProgram string
	WaterProgram   string
	RoomTemp       string
	WaterTemp      string
	ResultingWT    string
	ActualWaterUp  string
	ActualWaterLo  string
	DesiredHeater  string
	Modulation     string
}

type cmdKind int

const (
	cmdPauseFor cmdKind = iota
	cmdPausePermanent
	cmdResume
	cmdSetAutoPause
	cmdTriggerBoost
)

type command struct {
	kind     cmdKind
	duration time.Duration
	enabled  bool
	reply    chan error
}

type Controller struct {
	sheet   gs.Client
	parser  *us.Parser
	can     us.Client
	sensors temp.Client
	cfg     Config

	cmds chan command

	mu     sync.RWMutex
	status Status
}

func NewController(sheet gs.Client, parser *us.Parser, can us.Client, sensors temp.Client, cfg Config) *Controller {
	return &Controller{
		sheet:   sheet,
		parser:  parser,
		can:     can,
		sensors: sensors,
		cfg:     cfg,
		cmds:    make(chan command, 16),
		status: Status{
			PauseTimeRanges: cfg.PauseTimeRanges,
		},
	}
}

func (c *Controller) Run(ctx context.Context) {
	runForever(ctx, c.sheet, c.parser, c.can, c.sensors, c.cfg, c)
}

func (c *Controller) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.status
}

func (c *Controller) setStatus(st Status) {
	c.mu.Lock()
	c.status = st
	c.mu.Unlock()
}

func (c *Controller) PauseFor(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("pause duration must be positive, got %v", d)
	}
	return c.send(command{kind: cmdPauseFor, duration: d})
}

func (c *Controller) PausePermanent() error {
	return c.send(command{kind: cmdPausePermanent})
}

func (c *Controller) Resume() error {
	return c.send(command{kind: cmdResume})
}

func (c *Controller) SetAutoPause(enabled bool) error {
	return c.send(command{kind: cmdSetAutoPause, enabled: enabled})
}

func (c *Controller) TriggerDHWBoost() error {
	return c.send(command{kind: cmdTriggerBoost})
}

func (c *Controller) send(cmd command) error {
	cmd.reply = make(chan error, 1)
	select {
	case c.cmds <- cmd:
	case <-time.After(5 * time.Second):
		return fmt.Errorf("controller command queue full")
	}
	select {
	case err := <-cmd.reply:
		return err
	case <-time.After(10 * time.Second):
		return fmt.Errorf("controller command timed out")
	}
}
