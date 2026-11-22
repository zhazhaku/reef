// Reef - Ultra-lightweight personal AI agent
//
// reef_executor.go provides the production ExecutorClient implementation
// for the LHT engine. It wraps the in-process reef.ReefBridge (ServerBridge
// in gateway mode) so Generator/Evaluator/Reviewer subtasks are dispatched
// to the connected reef cluster with the target role as required_role.

package lht

import (
	"context"
	"fmt"
	"time"

	"github.com/zhazhaku/reef/pkg/reef"
)

// DefaultExecuteSyncTimeout is the timeout used by ExecuteSync when the caller
// passes a timeout <= 0. It can be overridden at runtime for deployments that
// need longer or shorter waits.
var DefaultExecuteSyncTimeout = 5 * time.Minute

// executeSyncPollInterval is the short-polling interval used while waiting
// for a task to reach a terminal state (task requirement: 500ms–1s).
const executeSyncPollInterval = 500 * time.Millisecond

// BridgeExecutor submits LHT subtasks to a connected reef cluster via the
// reef.ReefBridge. Each SubmitTask call is forwarded as a new reef task with
// the target role (lht-gen / lht-eval / lht-rev) as required_role, so the
// scheduler can route it to a matching client.
type BridgeExecutor struct {
	bridge reef.ReefBridge
}

// NewBridgeExecutor creates an ExecutorClient that dispatches subtasks to the
// reef scheduler using bridge (typically reefSrv.Bridge() in gateway mode).
func NewBridgeExecutor(bridge reef.ReefBridge) *BridgeExecutor {
	return &BridgeExecutor{bridge: bridge}
}

// SubmitTask submits a task to the reef cluster with the given role as
// required_role and returns the task ID (or a descriptive error).
//
// Deprecated: fire-and-forget submission returns only the task ID and never
// confirms the task actually completed. Prefer ExecuteSync.
func (be *BridgeExecutor) SubmitTask(role, taskDescription string) (string, error) {
	if be.bridge == nil {
		return "", fmt.Errorf("BridgeExecutor: reef bridge is nil")
	}
	taskID, err := be.bridge.SubmitTask(taskDescription, role, nil, reef.TaskOptions{})
	if err != nil {
		return "", fmt.Errorf("BridgeExecutor SubmitTask(role=%s): %w", role, err)
	}
	return taskID, nil
}

// ExecuteSync submits a task with the given role and blocks until the task
// reaches a terminal state, returning the final result text. This is the
// P0-1 fix for the fire-and-forget bug E1: the engine can now wait for the
// actual subtask result instead of advancing on a bare task ID.
//
// The task is polled with short intervals (executeSyncPollInterval) until:
//   - TaskCompleted  → returns task.Result.Text
//   - TaskFailed     → returns an error containing task.Error
//   - TaskEscalated  → returns an error containing task.Error
//   - TaskCancelled  → returns an error (task was cancelled while waiting)
//
// If the task has not reached a terminal state before the timeout expires, a
// timeout error is returned. A timeout <= 0 uses DefaultExecuteSyncTimeout.
// A nil bridge returns an error immediately.
func (be *BridgeExecutor) ExecuteSync(role, taskDescription string, timeout time.Duration) (string, error) {
	if be.bridge == nil {
		return "", fmt.Errorf("BridgeExecutor ExecuteSync(role=%s): reef bridge is nil", role)
	}
	if timeout <= 0 {
		timeout = DefaultExecuteSyncTimeout
	}

	taskID, err := be.bridge.SubmitTask(taskDescription, role, nil, reef.TaskOptions{})
	if err != nil {
		return "", fmt.Errorf("BridgeExecutor ExecuteSync(role=%s) submit: %w", role, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Short-poll until a terminal state or the deadline expires.
	for {
		snapshot, err := be.bridge.QueryTask(taskID)
		if err != nil {
			return "", fmt.Errorf("BridgeExecutor ExecuteSync(task=%s) query: %w", taskID, err)
		}

		if snapshot != nil {
			switch reef.TaskStatus(snapshot.Status) {
			case reef.TaskCompleted:
				if snapshot.Result != nil {
					return snapshot.Result.Text, nil
				}
				return "", nil
			case reef.TaskFailed, reef.TaskEscalated:
				if snapshot.Error != nil && snapshot.Error.Message != "" {
					return "", fmt.Errorf("BridgeExecutor ExecuteSync(task=%s) %s: %s", taskID, snapshot.Status, snapshot.Error.Message)
				}
				return "", fmt.Errorf("BridgeExecutor ExecuteSync(task=%s) %s", taskID, snapshot.Status)
			case reef.TaskCancelled:
				return "", fmt.Errorf("BridgeExecutor ExecuteSync(task=%s) task cancelled before completion", taskID)
			}
		}

		timer := time.NewTimer(executeSyncPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("BridgeExecutor ExecuteSync(task=%s) timeout after %v", taskID, timeout)
		case <-timer.C:
		}
	}
}

// Compile-time interface assertion.
var _ ExecutorClient = (*BridgeExecutor)(nil)
