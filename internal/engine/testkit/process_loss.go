package testkit

import "errors"

// ErrProcessLost ends a commit the way a lost process does.
var ErrProcessLost = errors.New("testkit: process lost")

// FaultPoint names one boundary where a test ends the running process or loses
// a response.
type FaultPoint string

const (
	// FaultBeforeCommit is the boundary before a state replacement.
	FaultBeforeCommit FaultPoint = "before_commit"
	// FaultAfterCommit is the boundary after a state replacement, before the
	// caller learns its result.
	FaultAfterCommit         FaultPoint = "after_commit"
	FaultSpawnAfterAttach    FaultPoint = "spawn_after_attach"
	FaultResultBeforeReceipt FaultPoint = "result_before_receipt"
	FaultSubmitResponseLost  FaultPoint = "submit_response_lost"
)

type lostProcess struct{ err error }

// InterruptCommits wraps the installation admission that a run store holds
// through each commit, so that fault can end the process on either side of the
// state replacement. Run the commit under UntilProcessLost.
func InterruptCommits(acquire func() (func(), error), fault func(FaultPoint) error) func() (func(), error) {
	return func() (func(), error) {
		release := func() {}
		if acquire != nil {
			var err error
			if release, err = acquire(); err != nil {
				return nil, err
			}
		}
		if err := fault(FaultBeforeCommit); err != nil {
			release()
			return nil, err
		}
		return func() {
			release()
			if err := fault(FaultAfterCommit); err != nil {
				panic(lostProcess{err})
			}
		}, nil
	}
}

// UntilProcessLost runs action until it returns or a fault after a commit ends
// it, and returns the error of whichever came first.
func UntilProcessLost(action func() error) (err error) {
	defer func() {
		switch lost := recover().(type) {
		case nil:
		case lostProcess:
			err = lost.err
		default:
			panic(lost)
		}
	}()
	return action()
}
