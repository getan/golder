package appsession

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/browserctl"
)

// A discovered view is borrowed, not owned. Registering an operator lets the
// person use its surface, but must never extend its lifetime with a heartbeat.
func registerBorrowedSharedBrowser(view *browserhost.RemoteView) (func(), bool) {
	return registerBrowserOperator(view.Socket, view.BrowserID, sharedBrowserOperator{view}, true)
}

type sharedBrowserOperator struct{ view *browserhost.RemoteView }

func (a sharedBrowserOperator) SendOperatorInput(ctx context.Context, in BrowserOperatorInput) error {
	return a.view.SendOperatorInput(ctx, browserhost.OperatorInput{BrowserID: in.BrowserID, TabID: in.TabID, TargetID: in.TargetID, Kind: in.Kind, X: in.X, Y: in.Y, DeltaY: in.DeltaY, Text: in.Text, Key: in.Key})
}

func (a sharedBrowserOperator) ChromeAction(ctx context.Context, name string, params any, target browserctl.Target, timeout time.Duration) (json.RawMessage, browserctl.Meta, error) {
	raw, err := json.Marshal(map[string]any{"id": "gui-operator", "action": name, "params": params, "target": target, "timeoutMs": timeout.Milliseconds()})
	if err != nil {
		return nil, browserctl.Meta{}, err
	}
	out, err := a.view.OperatorAction(ctx, raw)
	if err != nil {
		return nil, browserctl.Meta{}, err
	}
	var response struct {
		OK     bool              `json:"ok"`
		Result json.RawMessage   `json:"result"`
		Meta   browserctl.Meta   `json:"meta"`
		Error  *browserctl.Error `json:"error"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return nil, browserctl.Meta{}, err
	}
	if !response.OK {
		if response.Error != nil {
			return nil, response.Meta, response.Error
		}
		return nil, response.Meta, fmt.Errorf("operator action failed")
	}
	return response.Result, response.Meta, nil
}
