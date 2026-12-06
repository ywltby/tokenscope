package main

import (
	"errors"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/controller"
)

func TestCloseFlowQuarantinesAndCoalescesClose(t *testing.T) {
	open := false
	shows := 0
	c := closeFlow{
		ready: func() bool { return false }, promptOpen: func() bool { return open },
		prompt: func() { open = true; shows++ },
		read:   func() controller.CloseAction { t.Fatal("quarantined close read a remembered action"); return "" },
		apply:  func(controller.CloseAction) { t.Fatal("quarantined close applied a business action") },
	}
	c.request()
	c.request()
	c.choose(controller.CloseQuit, true)
	if shows != 1 {
		t.Fatalf("quarantined close showed %d prompts", shows)
	}
	open = false
	c.request()
	if shows != 2 {
		t.Fatalf("cancelled prompt did not permit later close: %d", shows)
	}
}

func TestCloseFlowRememberedAndPromptedActions(t *testing.T) {
	for _, action := range []controller.CloseAction{controller.CloseMinimize, controller.CloseQuit, controller.CloseAsk} {
		t.Run(string(action), func(t *testing.T) {
			var applied controller.CloseAction
			prompts := 0
			c := closeFlow{ready: func() bool { return true }, promptOpen: func() bool { return false },
				prompt: func() { prompts++ }, read: func() controller.CloseAction { return action },
				apply: func(a controller.CloseAction) { applied = a },
			}
			c.request()
			if action == controller.CloseAsk {
				if prompts != 1 || applied != "" {
					t.Fatalf("ask applied=%s prompts=%d", applied, prompts)
				}
			} else if prompts != 0 || applied != action {
				t.Fatalf("preset applied=%s prompts=%d want=%s", applied, prompts, action)
			}
		})
	}
}

func TestCloseFlowWaitsForRememberWriteAndRetries(t *testing.T) {
	var finish func(error)
	writes, applies, prompts, failures := 0, 0, 0, 0
	c := closeFlow{ready: func() bool { return true }, promptOpen: func() bool { return false }, prompt: func() { prompts++ },
		read: func() controller.CloseAction { return controller.CloseAsk }, apply: func(controller.CloseAction) { applies++ },
		save:   func(a controller.CloseAction, done func(error)) { writes++; finish = done },
		failed: func(error) { failures++ },
	}
	c.choose(controller.CloseMinimize, true)
	c.request()
	c.choose(controller.CloseQuit, true)
	if writes != 1 || applies != 0 || prompts != 0 {
		t.Fatalf("overlapping write or action: %d %d %d", writes, applies, prompts)
	}
	finish(errors.New("synthetic failure"))
	if applies != 0 || prompts != 1 || failures != 1 {
		t.Fatalf("save failure did not retain confirmation: %d %d %d", applies, prompts, failures)
	}
	c.choose(controller.CloseQuit, true)
	finish(nil)
	if applies != 1 || writes != 2 {
		t.Fatalf("retry did not finish once: %d %d", applies, writes)
	}
}
