package installation

import (
	"fmt"
	"path/filepath"
)

func verifyRegisteredTargetIdentity(record RegistryRecord) error {
	if err := assertInstallSource(record.Target); err != nil {
		return fmt.Errorf("UNREGISTERED_INSTALL: registered target is not an installed artifact: %w", err)
	}
	observed, err := installedTreeReceipt(record.Target)
	if err != nil {
		return fmt.Errorf("UNREGISTERED_INSTALL: registered target identity cannot be read: %w", err)
	}
	_, err = registeredTargetIdentity(record, observed)
	return err
}

func registeredTargetIdentity(record RegistryRecord, observed PackageReceiptReport) (PackageReceiptReport, error) {
	identity, err := installedPackageIdentity(observed, record.Host)
	if err != nil {
		return identity, fmt.Errorf("UNREGISTERED_INSTALL: registered target identity cannot be read: %w", err)
	}
	digest, expected := identity.Digest, record.InstalledDigest
	if record.RuntimeDigest != "" {
		digest, expected = runtimePackageDigest(identity.Entries), record.RuntimeDigest
	}
	if expected != "" && digest != expected {
		return identity, fmt.Errorf("UNREGISTERED_INSTALL: registered target digest is stale")
	}
	return identity, nil
}

func absPath(path string) string {
	full, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(full)
}
