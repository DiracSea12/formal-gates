package workflow

import "fmt"

// Task owns the scheduling state and the current business attempt. Generation
// changes only when the authorized obligation changes, never on physical loss.
type Task struct {
	Status     TaskStatus `json:"status"`
	Generation uint64     `json:"generation"`
	AttemptID  string     `json:"attemptId,omitempty"`
}

func (s *State) TaskStatusOf(key TaskKey) TaskStatus {
	if task, ok := s.Tasks[key]; ok {
		return task.Status
	}
	return TaskQueued
}

func (s *State) TransitionTask(key TaskKey, status TaskStatus) error {
	if !key.Valid() {
		return fmt.Errorf("decision: task key %q invalid", key.String())
	}
	if err := TaskTransition(s.TaskStatusOf(key), status); err != nil {
		return err
	}
	s.setTaskStatus(key, status)
	return nil
}

func (s *State) setTaskStatus(key TaskKey, status TaskStatus) {
	if s.Tasks == nil {
		s.Tasks = map[TaskKey]Task{}
	}
	task := s.Tasks[key]
	if task.Generation == 0 {
		task.Generation = 1
	}
	task.Status = status
	s.Tasks[key] = task
}

func (s *State) replaceTaskObligation(key TaskKey) {
	task := s.Tasks[key]
	task.Generation++
	task.Status, task.AttemptID = TaskQueued, ""
	s.Tasks[key] = task
}

func (s *State) taskStatuses() map[TaskKey]TaskStatus {
	statuses := make(map[TaskKey]TaskStatus, len(s.Tasks))
	for key, task := range s.Tasks {
		statuses[key] = task.Status
	}
	return statuses
}

func (s *State) ActiveAttempts() map[TaskKey]Attempt {
	return s.currentAttempts(false)
}

func (s *State) EndedAttempts() map[TaskKey]Attempt {
	return s.currentAttempts(true)
}

func (s *State) currentAttempts(ended bool) map[TaskKey]Attempt {
	values := map[TaskKey]Attempt{}
	for key, task := range s.Tasks {
		if attempt, ok := s.Attempts[task.AttemptID]; ok && attempt.Ended == ended {
			values[key] = attempt
		}
	}
	return values
}

func (s *State) CurrentAttempt(key TaskKey) (Attempt, bool) {
	task, ok := s.Tasks[key]
	if !ok || task.AttemptID == "" {
		return Attempt{}, false
	}
	attempt, ok := s.Attempts[task.AttemptID]
	return attempt, ok
}

func (s *State) storeAttempt(attempt Attempt, ended bool) {
	if s.Attempts == nil {
		s.Attempts = map[string]Attempt{}
	}
	task := s.Tasks[attempt.Task]
	if task.Generation == 0 {
		task.Generation = 1
	}
	if attempt.Generation == 0 {
		attempt.Generation = task.Generation
	}
	attempt.Ended = ended
	task.AttemptID = attempt.ID
	s.Tasks[attempt.Task] = task
	s.Attempts[attempt.ID] = attempt
}

// releaseAttempt clears only the current pointer; original attempts and their
// execution evidence remain in the single index for late facts and costs.
func (s *State) releaseAttempt(key TaskKey, ended bool) {
	attempt, ok := s.CurrentAttempt(key)
	if !ok || attempt.Ended != ended {
		return
	}
	task := s.Tasks[key]
	task.AttemptID = ""
	s.Tasks[key] = task
}

// A stopped review awaiting a clean context retains its obligation but not a
// dispatch slot. An authorized replacement takes the slot again when retired.
func (a Attempt) holdsDispatchCapacity() bool {
	execution, exists := a.CurrentExecution()
	return !exists || !execution.InheritedReviewContext || !execution.Stopped() || execution.RetiredReason != ""
}

func (a Attempt) BudgetExhausted() bool {
	return a.MaxAttempts > 0 && a.BusinessFailures >= a.MaxAttempts
}

// PendingActions projects the current signed obligations without storing a
// second task or attempt index. Original issuance metadata belongs to Attempt.
func (s *State) PendingActions() map[string]PendingAction {
	values := map[string]PendingAction{}
	for _, attempt := range s.ActiveAttempts() {
		values[attempt.ActionID] = PendingAction{ActionID: attempt.ActionID, Task: attempt.Task, Step: string(attempt.Step), AttemptID: attempt.ID, ReviewSeries: attempt.ReviewSeries}
	}
	return values
}
