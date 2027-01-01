package acpclient

import (
	"context"
	"errors"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

// SessionCompactor exposes the control only on profiles with a verified
// command protocol. The individual session must also advertise the command.
func (c *Client) SessionCompactor() agentclient.CompactingClient {
	c.mu.Lock()
	defer c.mu.Unlock()
	if allow := c.opts.Protocol.CompactCommand; allow != nil && allow(c.verifiedNativeVersion()) {
		return commandCompactor{client: c}
	}
	return nil
}

type commandCompactor struct {
	// client owns the command, native connection and invocation slot.
	client *Client
}

func (control commandCompactor) Compact(ctx context.Context, request acpmeta.CompactRequest) (acpmeta.CompactResponse, error) {
	prompt := acp.PromptRequest{SessionId: acp.SessionId(request.SessionID), Prompt: []acp.ContentBlock{acp.TextBlock("/compact")}}
	run, err := control.client.reservePrompt(ctx, prompt, agentclient.PromptOptions{}, true)
	if err != nil {
		return acpmeta.CompactResponse{}, err
	}
	r := run()
	o := r.Outcome
	if o == nil {
		if r.Receipt.OperationError != nil {
			return acpmeta.CompactResponse{}, r.Receipt.OperationError
		}
		return acpmeta.CompactResponse{}, errors.New("missing native compaction outcome")
	}
	// A private control has no corresponding host message or input receipt.
	o.Turn.ConsumedInputIDs = nil
	err = errors.Join(r.Receipt.OperationError, o.OperationError, o.NativeFailure, o.DeliveryError)
	if o.Turn.Status == acpmeta.NativeTurnCancelled || o.Compaction != nil && o.Compaction.Status == acpmeta.CompactionCancelled {
		o.Turn.Status = acpmeta.NativeTurnCancelled
		err = errors.Join(err, context.Canceled)
	} else if err != nil || o.StopReason == nil || *o.StopReason != acp.StopReasonEndTurn || o.Compaction == nil || o.Compaction.Status != "" {
		o.Turn.Status = acpmeta.NativeTurnFailed
		if err == nil {
			err = errors.New("native command did not confirm compaction")
		}
	}
	res := acpmeta.CompactResponse{Status: o.Turn.Status, Meta: acpmeta.WithNativeTurn(nil, o.Turn)}
	if o.Turn.NativeTurnID != nil {
		res.TurnID = *o.Turn.NativeTurnID
	}
	if err == nil {
		res.Compaction = o.Compaction
	}
	return res, err
}

// Command lists can arrive just after session/new or resume. Only an explicit
// control waits for that existing notification. Never submit a slash command
// as a model prompt on a custom agent that did not advertise it.
func (c *Client) awaitCompactCommand(t *turn) error {
	c.mu.Lock()
	ready := t.session.commandsReady
	c.mu.Unlock()
	if ready != nil {
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-ready:
		case <-timer.C:
		case <-t.preparation.Done():
			return t.preparation.Err()
		case <-c.ctx.Done():
			return ErrRestartRequired
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.session.compactCommand {
		return acp.NewMethodNotFound(acpmeta.CompactMethod)
	}
	return nil
}
