//go:build !dev && !allons_dev

package local

import "context"

// The release build's half of the localhost listener (DESIGN.md §14.5, §17).
//
// This file names local/devserve nowhere, which is the whole of its job: a
// release binary holds no reference to the package, so the listener, the
// rendezvous file, and the port parsing are not linked in. "Release builds
// compile the inspector out entirely" is a claim about the binary, and it is kept
// by having no import to drop rather than by a flag that defaults to off.
//
// A release build therefore **binds nothing and writes nothing**. That is not a
// missing feature: a user's real workspace on a machine with an unannounced
// listening socket is an attack surface its owner never consented to and cannot
// see, and the handler behind it carries the application's writes. The inspector
// remains available in-process to the WebView, which is the only caller a
// released desktop application has (DESIGN.md §11.1).

// listen does nothing, and there is nothing to configure to make it do
// something. ALLONS_DEV_PORT is not read here — a release binary that honoured
// an environment variable by opening a port would be exactly the surface this
// build does not have.
func (k *devKit) listen(*appImpl) error { return nil }

// stop has no listener to close and no address to unrecord.
func (k *devKit) stop(context.Context) error { return nil }
