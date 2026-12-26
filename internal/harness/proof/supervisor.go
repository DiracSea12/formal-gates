package proof

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/jsondoc"
)

// JobClaimed recognizes complete process records and owner-only claim files.
// An owner-only claim reserves the job without proving its process lifetime.
func JobClaimed(directory string) (bool, error) {
	for _, name := range []string{"process.json", "owner"} {
		if _, err := os.Stat(filepath.Join(directory, name)); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}

// AcquireSupervisorLaunch reserves the launch of an unclaimed job. A claimed
// job returns no release, and a job whose launched supervisor is still starting
// returns a LockHeldError.
func AcquireSupervisorLaunch(directory string) (func(), error) {
	release, err := coordination.AcquirePathInDirectory(filepath.Join(directory, "supervisor-launch.lock"), "supervisor launch")
	if err != nil {
		return nil, err
	}
	if claimed, err := JobClaimed(directory); claimed || err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// SupervisorClaim is how the launch of a supervisor ended.
type SupervisorClaim struct {
	Unconfirmed string
	Err         error
}

// AwaitSupervisorClaim holds the launch reservation until the original process
// record or the supervisor's exit, however long a busy machine takes to start it.
func AwaitSupervisorClaim(directory string, cmd *exec.Cmd, release func()) <-chan SupervisorClaim {
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	result := make(chan SupervisorClaim, 1)
	go func() {
		defer release()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if claimed, err := JobClaimed(directory); claimed || err != nil {
				result <- SupervisorClaim{Err: err}
				return
			}
			select {
			case err := <-finished:
				claim := SupervisorClaim{}
				if claimed, claimErr := JobClaimed(directory); !claimed && claimErr == nil {
					claim.Unconfirmed = fmt.Sprintf("supervisor ended before publishing its original process identity: %v", err)
				} else {
					claim.Err = claimErr
				}
				result <- claim
				return
			case <-ticker.C:
			}
		}
	}()
	return result
}

type supervisorRecord struct {
	PID                 int     `json:"pid"`
	PGID                int     `json:"pgid"`
	Started             float64 `json:"started_at"`
	RequestDigest       string  `json:"request_digest"`
	ChildStartAttempted bool    `json:"child_start_attempted"`
}

// SupervisorExit is the request-bound exit receipt. Managed jobs include both
// execution identities, including when they cannot be obtained before exit.
type SupervisorExit struct {
	ExitCode            *int           `json:"exit_code"`
	ErrorText           *string        `json:"error"`
	StartedAt           float64        `json:"started_at"`
	FinishedAt          float64        `json:"finished_at"`
	RequestDigest       string         `json:"request_digest"`
	Streams             map[string]any `json:"streams"`
	ToolIdentity        *string        `json:"tool_identity,omitempty"`
	EnvironmentIdentity *string        `json:"environment_identity,omitempty"`
}

func ReadSupervisorExit(path string) (*SupervisorExit, error) {
	body, err := atomicfile.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeSupervisorExit(body)
}

func decodeSupervisorExit(body []byte) (*SupervisorExit, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var receipt *SupervisorExit
	if err := decoder.Decode(&receipt); err != nil {
		return nil, err
	}
	if receipt == nil {
		return nil, fmt.Errorf("check receipt is not an object")
	}
	if receipt.ExitCode == nil {
		return nil, fmt.Errorf("check receipt lacks an actual exit code")
	}
	if receipt.ErrorText == nil {
		return nil, fmt.Errorf("check receipt lacks an execution error")
	}
	return receipt, nil
}

func readSupervisor(directory string) (supervisorRecord, error) {
	var record supervisorRecord
	body, err := atomicfile.ReadFile(filepath.Join(directory, "process.json"))
	if err == nil {
		err = json.Unmarshal(body, &record)
	}
	return record, err
}
func supervisorMatches(record supervisorRecord) bool {
	if record.PID <= 0 || record.Started == 0 || !coordination.ProcessAlive(record.PID) {
		return false
	}
	created, ok := ProcessCreationTime(record.PID)
	if !ok {
		return false
	}
	delta := created.Unix() - int64(record.Started)
	return delta >= -2 && delta <= 2
}

// ObserveSupervisor validates identity before observing or cancelling the owned process group.
func ObserveSupervisor(directory, requestDigest string, cancel bool) (bool, error) {
	record, err := readSupervisor(directory)
	if err != nil {
		return false, err
	}
	return record.observe(requestDigest, cancel)
}

func (record supervisorRecord) observe(requestDigest string, cancel bool) (bool, error) {
	if record.RequestDigest != requestDigest {
		return false, fmt.Errorf("supervisor process differs from its request")
	}
	alive := supervisorMatches(record)
	if alive && cancel {
		actual, err := NativeProcessGroupID(record.PID)
		if err != nil || record.PGID <= 0 || actual != record.PGID {
			return false, fmt.Errorf("supervisor has no matching process group")
		}
		process, err := os.FindProcess(record.PID)
		if err != nil {
			return false, err
		}
		if err := TerminateJob(&exec.Cmd{Process: process}, record.PGID); err != nil {
			return false, err
		}
	}
	return alive, nil
}

// ObserveCheckExit reads the original claimed check after its supervisor exits.
// A staged path is returned only when publication stopped with one complete receipt.
func ObserveCheckExit(directory, requestDigest string, cancel bool) (*SupervisorExit, string, error) {
	record, err := readSupervisor(directory)
	if err != nil {
		return nil, "", err
	}
	if alive, err := record.observe(requestDigest, cancel); err != nil || alive {
		return nil, "", err
	}
	receipt, err := ReadSupervisorExit(filepath.Join(directory, "exit.json"))
	if err == nil {
		return receipt, "", nil
	}
	if !os.IsNotExist(err) {
		return nil, "", err
	}
	if record.PID > 0 && record.PGID > 0 && record.Started > 0 && record.ChildStartAttempted {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return nil, "", err
		}
		var staged string
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !atomicfile.IsStagedName(entry.Name()) {
				continue
			}
			path := filepath.Join(directory, entry.Name())
			body, err := atomicfile.ReadFile(path)
			if err != nil {
				return nil, "", err
			}
			candidate := stagedCheckReceipt(body, record)
			if candidate == nil {
				continue
			}
			if staged != "" {
				return nil, "", fmt.Errorf("owned check process has multiple staged exit receipts")
			}
			receipt, staged = candidate, path
		}
		if staged != "" {
			return receipt, staged, nil
		}
	}
	return nil, "", fmt.Errorf("owned check process is unknown without an exit receipt")
}

func stagedCheckReceipt(body []byte, record supervisorRecord) *SupervisorExit {
	receipt, err := decodeSupervisorExit(body)
	if err != nil || receipt.RequestDigest != record.RequestDigest || receipt.Streams == nil || receipt.ToolIdentity == nil || receipt.EnvironmentIdentity == nil ||
		receipt.StartedAt < record.Started || receipt.FinishedAt < receipt.StartedAt {
		return nil
	}
	value, err := jsondoc.Decode(body)
	if err != nil {
		return nil
	}
	canonical, err := jsondoc.CanonicalJSON(value)
	if err != nil || !bytes.Equal(canonical, body) {
		return nil
	}
	return receipt
}

func SupervisorAlive(directory string) bool {
	record, err := readSupervisor(directory)
	return err == nil && supervisorMatches(record)
}
