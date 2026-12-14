// Package trace reconstructs deterministic state without a desktop or provider.
package trace

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type Journal struct {
	Initial workflow.State   `json:"initial"`
	State   workflow.State   `json:"state"`
	Events  []workflow.Event `json:"events"`
	Error   string           `json:"error,omitempty"`
}

// MaxReplayStepsBytes bounds the encoded size of the stepped replay returned to
// clients so the whole response stays well under the workbench's response cap.
const MaxReplayStepsBytes = 8 << 20

// ReplayStep captures a single replayed event along with the reconstructed
// workflow.State immediately after reducing it. The state before a step is
// the previous step's After (or ReplayResult.Initial for the first step), so
// it is not repeated on the wire.
type ReplayStep struct {
	Index int            `json:"index"`
	Event workflow.Event `json:"event"`
	After workflow.State `json:"after"`
}

// BoundSteps returns steps unchanged when their JSON encoding fits in limit
// bytes. Otherwise it returns no steps and true, so callers can report that
// the stepped view was omitted instead of sending an oversized response.
func BoundSteps(steps []ReplayStep, limit int) ([]ReplayStep, bool, error) {
	encoded, err := json.Marshal(steps)
	if err != nil {
		return nil, false, err
	}
	if len(encoded) > limit {
		return nil, true, nil
	}
	return steps, false, nil
}

// ReplayResult holds the initial admission state, terminal reconstructed state,
// and per-event stepped snapshots bounded by the 4096-event replay limit.
type ReplayResult struct {
	Initial workflow.State `json:"initial"`
	State   workflow.State `json:"state"`
	Steps   []ReplayStep   `json:"steps"`
}

func Replay(capability, raw []byte, inputs map[string]workflow.Value) (workflow.State, error) {
	res, err := ReplaySteps(capability, raw, inputs)
	return res.State, err
}

func ReplaySteps(capability, raw []byte, inputs map[string]workflow.Value) (ReplayResult, error) {
	p, err := workflow.Compile(capability)
	if err != nil {
		return ReplayResult{}, err
	}
	if len(raw) > 16<<20 {
		return ReplayResult{}, errors.New("trace exceeds16 MiB")
	}
	var j Journal
	if err = workflow.DecodeStrict(raw, &j); err != nil {
		return ReplayResult{}, err
	}
	initial, err := workflow.NewState(p, j.Initial.RunID, j.Initial.SessionID, j.Initial.Epoch)
	if err != nil {
		return ReplayResult{}, err
	}
	if !reflect.DeepEqual(initial, j.Initial) {
		return ReplayResult{}, errors.New("trace initial state is not canonical admission")
	}
	if len(j.Events) > 4096 {
		return ReplayResult{}, errors.New("trace event limit exceeded")
	}
	steps := make([]ReplayStep, 0, len(j.Events))
	s := j.Initial
	for i, e := range j.Events {
		next, _, err := workflow.Reduce(p, s, e, inputs)
		if err != nil {
			return ReplayResult{Initial: j.Initial, State: s, Steps: steps}, fmt.Errorf("event %d: %w", e.Sequence, err)
		}
		steps = append(steps, ReplayStep{
			Index: i,
			Event: e,
			After: next,
		})
		s = next
	}
	if !reflect.DeepEqual(s, j.State) {
		return ReplayResult{Initial: j.Initial, State: s, Steps: steps}, errors.New("reconstructed state disagrees with recorded terminal state")
	}
	return ReplayResult{
		Initial: j.Initial,
		State:   s,
		Steps:   steps,
	}, nil
}
