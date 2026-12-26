; File > Quit leaves the shared server running. The previous uninstaller
; can remove the desktop app but leave the running sidecar locked.
!macro NSIS_HOOK_PREINSTALL
  ${If} ${FileExists} "$INSTDIR\agentsview.exe"
    ClearErrors
    FileOpen $0 "$INSTDIR\agentsview.exe" a
    ${If} ${Errors}
      ; Run the bundled CLI, never an executable from a user-selected
      ; directory. Tauri stages it beside the desktop binary at build time.
      !searchreplace SIDECAR "${MAINBINARYSRCPATH}" "${MAINBINARYNAME}.exe" "agentsview.exe"
      InitPluginsDir
      File "/oname=$PLUGINSDIR\agentsview.exe" "${SIDECAR}"
      nsExec::ExecToLog '"$PLUGINSDIR\agentsview.exe" serve stop'
      Pop $0

      ; serve stop can succeed without finding a server. Check the file
      ; itself before NSIS can silently skip it during extraction.
      ClearErrors
      FileOpen $0 "$INSTDIR\agentsview.exe" a
      ${If} ${Errors}
        MessageBox MB_ICONSTOP|MB_OK "Cannot update $INSTDIR\agentsview.exe. Close AgentsView and stop its server, then try again." /SD IDOK
        SetErrorLevel 1
        Abort
      ${EndIf}
    ${EndIf}
    FileClose $0
  ${EndIf}
!macroend
