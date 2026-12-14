package billing

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// Replay pins determinism (R30, R31). The histories in testdata are real
// histories from the local dev server (`temporal workflow show -o json`):
//   - history_before_recurring.json: a bill started with the code from
//     before recurring bills, with one line item. The new checks (R29, the
//     R30 guard, R31) must not change its commands.
//   - history_recurring_catchup.json: a recurring next bill whose period had
//     ended. It closed at once and ran OpenNextBill.
//
// The workflow ID must be the real one, because the workflow checks that it
// is the bill_id (R1). If a code change makes this test fail, the change is
// not safe for running workflows: use workflow.GetVersion.
func TestReplayRecordedHistories(t *testing.T) {
	for file, workflowID := range map[string]string{
		"testdata/history_before_recurring.json":  "4e079c9f-c6eb-4ee4-8262-1ee29d1957d9",
		"testdata/history_recurring_catchup.json": "c47228f5-66e8-5548-9202-003f108ad12d",
	} {
		t.Run(file, func(t *testing.T) {
			f, err := os.Open(file)
			require.NoError(t, err)
			defer f.Close()
			h, err := client.HistoryFromJSON(f, client.HistoryJSONOptions{})
			require.NoError(t, err)
			r := worker.NewWorkflowReplayer()
			r.RegisterWorkflow(BillWorkflow)
			require.NoError(t, r.ReplayWorkflowHistoryWithOptions(nil, h, worker.ReplayWorkflowHistoryOptions{
				OriginalExecution: workflow.Execution{ID: workflowID},
			}))
		})
	}
}
