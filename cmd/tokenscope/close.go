package main

import "github.com/ywltby/tokenscope/internal/app/controller"

// closeFlow belongs to the native UI thread. In the quarantined branch the
// only callable effect is showing the privacy exit confirmation.
type closeFlow struct {
	ready, promptOpen func() bool
	prompt            func()
	read              func() controller.CloseAction
	apply             func(controller.CloseAction)
	save              func(controller.CloseAction, func(error))
	failed            func(error)
	writing           bool
}

func (c *closeFlow) request() {
	if c.writing || c.promptOpen() {
		return
	}
	if !c.ready() {
		c.prompt()
		return
	}
	switch action := c.read(); action {
	case controller.CloseMinimize, controller.CloseQuit:
		c.apply(action)
	default:
		c.prompt()
	}
}

func (c *closeFlow) choose(action controller.CloseAction, remember bool) {
	if !c.ready() || c.writing {
		return
	}
	if action != controller.CloseMinimize && action != controller.CloseQuit {
		return
	}
	if !remember {
		c.apply(action)
		return
	}
	c.writing = true
	c.save(action, func(err error) {
		c.writing = false
		if !c.ready() {
			return
		}
		if err != nil {
			c.failed(err)
			c.prompt()
			return
		}
		c.apply(action)
	})
}
