package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
)

const (
	Switching   = "switching"
	Switched    = "switched"
	SmokePassed = "smoke-passed"
	Publishing  = "publishing"
)

var ErrPublicationPending = errors.New("INSTALL_PUBLICATION_PENDING: finish the original installation publication before writing")

var ErrStaleFencingToken = errors.New("STALE_FENCING_TOKEN")

// ErrInactiveInstallation is the write refusal when the owning registry record
// no longer grants the caller's installation credentials.
var ErrInactiveInstallation = fmt.Errorf("%w: owning installation is no longer active", ErrStaleFencingToken)

func RecoverablePublication(phase string, prepared bool) bool {
	return phase == Publishing || prepared && (phase == Switching || phase == Switched || phase == SmokePassed)
}

// LockPath names the lock that excludes registry writers from each other.
func LockPath(registry string) string {
	return filepath.Clean(registry) + ".lock"
}

func TransactionPath(registry string) string {
	return filepath.Clean(registry) + ".transaction.json"
}

// PublicationPending checks the installer's journal while the registry lock
// is held. A prepared install can wait for current work without fencing it.
func PublicationPending(registry string) (bool, error) {
	state, err := InstallationJournalState(registry)
	return state.Pending, err
}

// SettledJournalState waits for a live publication, whose installer holds the
// registry lock until it ends. A state still pending was left by an interrupted
// installer. Callers must not hold the registry lock.
func SettledJournalState(registry string) (JournalState, error) {
	state, err := InstallationJournalState(registry)
	if err != nil || !state.Pending {
		return state, err
	}
	release, err := coordination.AcquireExistingPathWaiting(LockPath(registry), "installation publication")
	if err != nil {
		return JournalState{}, err
	}
	defer release()
	return InstallationJournalState(registry)
}

// JournalState is the installation journal's projection for callers that do
// not open maintenance locks.
type JournalState struct {
	Pending bool
	// CleanupLauncher is the stable launcher of a committed install, whose
	// invocation can finish that install's cleanup.
	CleanupLauncher string
	// Cleanup lists the paths a committed transaction still removes. The
	// journal is deleted only after all of them are gone.
	Cleanup []string
}

// InstallationJournalState projects publication and eligible cleanup from
// the same installation journal without opening maintenance locks.
func InstallationJournalState(registry string) (JournalState, error) {
	data, err := atomicfile.ReadFile(TransactionPath(registry))
	if errors.Is(err, fs.ErrNotExist) {
		return JournalState{}, nil
	}
	if err != nil {
		return JournalState{}, err
	}
	var journal struct {
		Phase     string    `json:"phase"`
		Prepared  *struct{} `json:"preparedInstall"`
		Operation string    `json:"operation"`
		Binary    struct {
			Path string `json:"path"`
		} `json:"binary"`
		Staged []string `json:"staged"`
	}
	err = json.Unmarshal(data, &journal)
	state := JournalState{Pending: RecoverablePublication(journal.Phase, journal.Prepared != nil)}
	if journal.Phase == "committed" {
		state.Cleanup = journal.Staged
		if journal.Operation == "install" {
			state.CleanupLauncher = journal.Binary.Path
		}
	}
	return state, err
}
