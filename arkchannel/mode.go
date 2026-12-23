package arkchannel

// Mode says who opens and closes the wallet's channels.
type Mode uint8

const (
	// ModeManual leaves every channel to explicit requests. It is the
	// default, so a wallet that never opted in keeps full control.
	ModeManual Mode = iota

	// ModeAutomatic lets the daemon open, refresh and reopen a channel.
	ModeAutomatic

	// ModeClosing closes the remaining channels and then becomes manual.
	// It is stored, so that turning channels off survives a restart.
	ModeClosing
)
