// Package fees is the Encore service of the Fees API. It holds the REST
// endpoints, the Postgres store and the Temporal worker of the Bill workflow.
package fees

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"encore.app/billing"
)

// temporalClient is the part of client.Client the API uses. Tests replace it.
type temporalClient interface {
	ExecuteWorkflow(ctx context.Context, opts client.StartWorkflowOptions, workflow interface{}, args ...interface{}) (client.WorkflowRun, error)
	UpdateWorkflow(ctx context.Context, opts client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error)
	SignalWorkflow(ctx context.Context, workflowID, runID, signalName string, arg interface{}) error
	QueryWorkflowWithOptions(ctx context.Context, req *client.QueryWorkflowWithOptionsRequest) (*client.QueryWorkflowWithOptionsResponse, error)
}

//encore:service
type Service struct {
	store    *Store
	temporal temporalClient
	now      func() time.Time
	// timeout limits each call to Temporal; past it the API gives 504.
	timeout time.Duration

	client client.Client
	worker worker.Worker
}

// temporalAddress is the dev server's address (spec R27).
func temporalAddress() string {
	if a := os.Getenv("TEMPORAL_ADDRESS"); a != "" {
		return a
	}
	return "localhost:7233"
}

func initService() (*Service, error) {
	c, err := client.Dial(client.Options{HostPort: temporalAddress(), Namespace: "default"})
	if err != nil {
		return nil, fmt.Errorf("connect to Temporal at %s (start it with `mkdir -p .temporal && temporal server start-dev --db-filename .temporal/fees.db`): %w", temporalAddress(), err)
	}
	store := &Store{db: db}
	w := worker.New(c, billing.TaskQueue, worker.Options{})
	w.RegisterWorkflow(billing.BillWorkflow)
	w.RegisterActivity(&billing.Activities{Store: store, Starter: billStarter{c}})
	if err := w.Start(); err != nil {
		c.Close()
		return nil, fmt.Errorf("start Temporal worker: %w", err)
	}
	return &Service{store: store, temporal: c, now: time.Now, timeout: 10 * time.Second, client: c, worker: w}, nil
}

// Shutdown stops the worker and closes the Temporal connection.
func (s *Service) Shutdown(force context.Context) {
	if s.worker != nil {
		s.worker.Stop()
	}
	if s.client != nil {
		s.client.Close()
	}
}

// billStarter starts the next bill of a recurring chain from the OpenNextBill
// activity (R30). It uses the same options as CreateBill. If the workflow ID
// is already used, the bill exists, so a retry succeeds.
type billStarter struct{ c temporalClient }

func (b billStarter) StartBill(ctx context.Context, in billing.WorkflowInput) error {
	_, err := b.c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                                       billing.WorkflowID(in.BillID),
		TaskQueue:                                billing.TaskQueue,
		WorkflowIDReusePolicy:                    enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, billing.BillWorkflow, in)
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	if errors.As(err, &started) {
		return nil
	}
	return err
}
