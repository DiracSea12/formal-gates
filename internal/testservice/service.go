// Package testservice owns private services started by repository fixtures.
package testservice

import (
	"os"
	"sync"
)

type Service struct {
	Process *os.Process
	stop    func() error
	done    <-chan struct{}
	join    func() error
	once    sync.Once
	err     error
}

// Stop terminates the service and waits for its owner to reap it.
func (s *Service) Stop() error {
	s.once.Do(func() { s.err = s.stop() })
	return s.err
}

// Done reports that the service owner has reaped the service.
func (s *Service) Done() <-chan struct{} { return s.done }

// Join waits for the service to exit without requesting termination.
func (s *Service) Join() error { return s.join() }
