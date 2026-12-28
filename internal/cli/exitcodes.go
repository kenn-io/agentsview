package cli

// Existing command outcomes stay distinct from the new CLI error classes.
// These values are part of the scripting contract in the command reference.
const (
	TokenUseExitOK                      = 0
	TokenUseExitErr                     = 1
	TokenUseExitNotFound                = 2
	TokenUseExitNoTokenData             = 3
	DataVersionTooNewExitCode           = 3
	RawSyncBackfillExitCode             = 2
	SessionExportCursorResetExitCode    = 4
	ConversationRevisionChangedExitCode = 5
	ConversationSessionNotFoundExitCode = 6

	UsageExitCode       = 64
	ValidationExitCode  = 65
	UnavailableExitCode = 69
)
