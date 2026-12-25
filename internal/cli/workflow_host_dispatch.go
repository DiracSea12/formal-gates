package cli

import "formal-gates/internal/host"

func (streams IO) supportsNativeChild(provider string) bool {
	descriptor, err := host.Lookup(provider)
	return err == nil && streams.nativeChild != nil && streams.nativeChildAvailable != nil && streams.nativeChildAvailable(descriptor.ID)
}
