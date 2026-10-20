// Package launch carries a retained Lemonade launch from its server to its card.
package launch

import "github.com/openabstractions/abstraction-resource/go/holder"

// Failure is a failed start that still owns a tree and its files.
type Failure struct {
	Cause error
	Owned holder.Owned
}

func (f *Failure) Error() string { return f.Cause.Error() }
func (f *Failure) Unwrap() error { return f.Cause }
