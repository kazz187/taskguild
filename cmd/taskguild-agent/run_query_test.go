package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	claudeagent "github.com/kazz187/claude-agent-sdk-go"
)

// fakeRun is what a client delivers for one run. A CLI that exits closes msgs
// and errs.
type fakeRun struct {
	msgs     chan claudeagent.Message
	errs     chan error
	runEnded chan error
}

func newFakeRun(messages ...claudeagent.Message) *fakeRun {
	r := &fakeRun{
		msgs:     make(chan claudeagent.Message, 10),
		errs:     make(chan error, 1),
		runEnded: make(chan error, 1),
	}
	for _, m := range messages {
		r.msgs <- m
	}

	return r
}

func (r *fakeRun) exit(err error) *fakeRun {
	if err != nil {
		r.errs <- err
	}

	close(r.msgs)
	close(r.errs)

	return r
}

func (r *fakeRun) collect(ctx context.Context) (*claudeagent.QueryResult, error) {
	return collectRun(ctx, r.msgs, r.errs, r.runEnded, func(claudeagent.Message) {})
}

func TestCollectRun_JoinsBackgroundTurns(t *testing.T) {
	t.Parallel()

	result, err := newFakeRun(
		&claudeagent.ResultMessage{Result: "Launched.\nNEXT_STATUS: Review", SessionID: "s"},
		&claudeagent.ResultMessage{Result: "The sub-agent is done.", SessionID: "s"},
	).exit(nil).collect(t.Context())

	require.NoError(t, err)
	assert.Len(t, result.Messages, 2)
	assert.Equal(t, "Review", parseNextStatus(result.Result.Result))
	assert.Contains(t, result.Result.Result, "The sub-agent is done.")
}

func TestCollectRun_Errors(t *testing.T) {
	t.Parallel()

	exit1 := claudeagent.NewProcessError("Command failed", 1, "")
	failed := &claudeagent.ResultMessage{IsError: true, Subtype: "error_max_turns", Errors: []string{"too many turns"}}

	t.Run("CLI dies without a result", func(t *testing.T) {
		t.Parallel()

		result, err := newFakeRun().exit(exit1).collect(t.Context())
		require.ErrorIs(t, err, exit1)
		assert.True(t, isStartupFailure(result, err))
	})
	t.Run("error result is reported by the result", func(t *testing.T) {
		t.Parallel()

		result, err := newFakeRun(failed).exit(exit1).collect(t.Context())
		require.NoError(t, err)
		assert.True(t, result.Result.IsError)
		assert.Equal(t, "too many turns", resultErrorText(result.Result))
	})
	t.Run("parse error is not fatal", func(t *testing.T) {
		t.Parallel()

		_, err := newFakeRun().exit(claudeagent.NewMessageParseError("bad", nil)).collect(t.Context())
		require.NoError(t, err)
	})
	t.Run("canceled", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		result, err := newFakeRun().exit(claudeagent.NewProcessError("killed", -1, "")).collect(ctx)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotNil(t, result)
	})
}

// A background shell command keeps the CLI alive after the run is over.
func TestCollectRun_DoesNotWaitForCLIExit(t *testing.T) {
	t.Parallel()

	r := newFakeRun(&claudeagent.ResultMessage{Result: "done"})
	r.runEnded <- nil

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	result, err := r.collect(ctx)
	require.NoError(t, err)
	assert.Equal(t, "done", result.Result.Result)
}
