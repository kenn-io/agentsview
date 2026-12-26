; File > Quit leaves the shared server running. Other clients can also
; hold the bundled executable open after the desktop app exits.
!macro NSIS_HOOK_PREINSTALL
  !insertmacro CheckIfAppIsRunning "$INSTDIR\agentsview.exe" "${PRODUCTNAME}"
!macroend
