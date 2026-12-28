; Per-user compatibility hooks for the MyGo v0.11.1 installer.
!include "LogicLib.nsh"
!include "WordFunc.nsh"

!searchparse /file "${__FILEDIR__}\..\mygo.json" '"version": "' TS_VERSION '"'
!define TS_NATIVE_NAME "io.github.ywltby.tokenscope"
!define TS_LEGACY_NAME "TokenScope"
!define TS_UNINSTALL "Software\Microsoft\Windows\CurrentVersion\Uninstall"
!define TS_NATIVE_UNINSTALL "${TS_UNINSTALL}\${TS_NATIVE_NAME}"
!define TS_OLD_UNINSTALL "${TS_UNINSTALL}\${TS_LEGACY_NAME}"
!define TS_OLD_APP "Software\TokenScope"
!define TS_RUN "Software\Microsoft\Windows\CurrentVersion\Run"
!define TS_APPROVED "Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run"

LangString TSUnsafeDirectory ${LANG_ENGLISH} "Choose an empty directory which is not shared with your previous TokenScope installation or user data."
LangString TSUnsafeDirectory ${LANG_SIMPCHINESE} "请选择不与旧版 TokenScope 或用户数据共用的空目录。"
LangString TSUnsafeLegacy ${LANG_ENGLISH} "The previous TokenScope directory is not safe to migrate. Nothing in it was removed."
LangString TSUnsafeLegacy ${LANG_SIMPCHINESE} "旧版 TokenScope 的目录不符合安全迁移条件，未移除其中的文件。"
LangString TSStillRunning ${LANG_ENGLISH} "Close the previous TokenScope window and exit the app, then retry the upgrade."
LangString TSStillRunning ${LANG_SIMPCHINESE} "请先退出仍在运行的旧版 TokenScope，再重试升级。"
LangString TSConfirmExit ${LANG_ENGLISH} "TokenScope is running. Exit TokenScope and continue installing?"
LangString TSConfirmExit ${LANG_SIMPCHINESE} "TokenScope 正在运行。是否退出 TokenScope 并继续安装？"
LangString TSExitFailed ${LANG_ENGLISH} "Could not confirm that TokenScope exited safely. Choose Exit from the tray menu and try again."
LangString TSExitFailed ${LANG_SIMPCHINESE} "无法确认 TokenScope 已安全退出。请在系统托盘菜单中选择「退出」后重试。"
LangString TSNewerInstalled ${LANG_ENGLISH} "A newer TokenScope version is already installed. This installer cannot downgrade it."
LangString TSNewerInstalled ${LANG_SIMPCHINESE} "已安装较新的 TokenScope，此安装程序不能降级。"
LangString TSUnsafeUninstall ${LANG_ENGLISH} "The uninstall path does not match a safe registered TokenScope installation."
LangString TSUnsafeUninstall ${LANG_SIMPCHINESE} "卸载目标与已登记的安全 TokenScope 安装目录不符，未执行卸载。"
LangString TSMigrationWriteFailed ${LANG_ENGLISH} "TokenScope could not finish migrating its previous installation."
LangString TSMigrationWriteFailed ${LANG_SIMPCHINESE} "TokenScope 未能完成旧版安装的迁移。"

Var OldTauriDir
Var TSOldPathKey
Var TSNewPathKey
Var TSNewDir
Var TSNewVersion
Var TSOldVersion
Var TSAllowed
Var TSCandidatePath
Var TSCandidateKey
Var TSLegacyState
Var TSProcessPath
Var TSProcessPID
Var TSProcessHandle
Var TSProcessStatus
Var TSPath
Var TSPathKey
Var TSPathState
Var TSLeft
Var TSRight
Var TSContains
Var TSOverlap
Var TSListDir
Var TSListMode
Var TSListOK
Var TSDirectoryEmpty
Var TSPowerShell
Var TSApprovalCopied
Var TSUninstallKey

!macro TSForbidExactRoot P VALUE
  StrCpy $TSPath "${VALUE}"
  Call ${P}TSInspectPath
  StrCmp "$1" "$TSPathKey" ts_safe_reject
!macroend

!macro TSPathFunctions P
; Walk a local drive from the root, never inspecting a child of a reparse
; point. Return -1 unsafe, 0 absent, 1 ordinary directory, 2 ordinary file.
; Existing components are expanded to long names. The physical-volume key
; makes aliases to the same disk compare identically without following links.
Function ${P}TSInspectPath
  Push $0
  Push $1
  Push $2
  Push $3
  Push $4
  Push $5
  Push $6
  Push $7
  Push $8
  StrCpy $TSPathState "-1"
  StrCpy $TSPathKey ""
  StrCpy $0 $TSPath 3
  StrCpy $1 $0 2 1
  StrCmp $1 ":\" 0 inspect_done
  System::Call 'kernel32::GetDriveTypeW(w r0)i.r1'
  StrCmp $1 "2" inspect_local
  StrCmp $1 "3" inspect_local
  StrCmp $1 "6" 0 inspect_done
inspect_local:
  StrCpy $2 $0 2
  System::Call 'kernel32::QueryDosDeviceW(w r2,w .r7,i ${NSIS_MAX_STRLEN})i.r8'
  IntCmp $8 0 inspect_done inspect_done
  IntCmp $8 ${NSIS_MAX_STRLEN} inspect_done 0 inspect_done
  StrCpy $1 $7 8
  StrCmp $1 "\Device\" 0 inspect_done
  ; Unlike the NSIS instruction of the same name, this Win32 call does
  ; lexical normalization only and does not look up the last component.
  System::Call 'kernel32::GetFullPathNameW(w "$TSPath",i ${NSIS_MAX_STRLEN},w .r2,p 0)i.r8'
  IntCmp $8 0 inspect_done inspect_done
  IntCmp $8 ${NSIS_MAX_STRLEN} inspect_done 0 inspect_done
  StrCpy $1 $2 "" 3
  StrCpy $2 $2 3
  StrCpy $3 "1"
inspect_component:
  StrCmp $1 "" inspect_return
  StrCpy $4 ""
inspect_char:
  StrCpy $5 $1 1
  StrCmp $5 "" inspect_lookup
  StrCpy $1 $1 "" 1
  StrCmp $5 "\" inspect_lookup
  StrCmp $5 ":" inspect_done
  StrCmp $5 "*" inspect_done
  StrCmp $5 "?" inspect_done
  StrCmp $5 "<" inspect_done
  StrCmp $5 ">" inspect_done
  StrCmp $5 "|" inspect_done
  StrCmp $5 '$\"' inspect_done
  StrCmp $5 "$\r" inspect_done
  StrCmp $5 "$\n" inspect_done
  StrCmp $5 "$\t" inspect_done
  StrCpy $4 "$4$5"
  Goto inspect_char
inspect_lookup:
  StrCmp $4 "" inspect_done
  StrCpy $5 $4 1 -1
  StrCmp $5 "." inspect_done
  StrCmp $5 " " inspect_done
  StrCpy $5 $2 1 -1
  StrCmp $5 "\" +2
  StrCpy $2 "$2\"
  StrCpy $2 "$2$4"
  StrCmp $3 "0" inspect_component
  System::Call 'kernel32::GetFileAttributesW(w r2)i.r5 ?e'
  Pop $6
  StrCmp $5 "-1" 0 inspect_attrs
  StrCmp $6 "2" inspect_missing
  StrCmp $6 "3" inspect_missing inspect_done
inspect_attrs:
  IntOp $6 $5 & 0x0400
  StrCmp $6 "0" 0 inspect_done
  IntOp $6 $5 & 0x0010
  StrCmp $6 "0" 0 inspect_long
  StrCmp $1 "" 0 inspect_done
  StrCpy $3 "2"
inspect_long:
  System::Call 'kernel32::GetLongPathNameW(w r2,w .r4,i ${NSIS_MAX_STRLEN})i.r8'
  IntCmp $8 0 inspect_done inspect_done
  IntCmp $8 ${NSIS_MAX_STRLEN} inspect_done 0 inspect_done
  StrCpy $2 "$4"
  Goto inspect_component
inspect_missing:
  StrCpy $3 "0"
  Goto inspect_component
inspect_return:
  StrCpy $TSPath "$2"
  StrCpy $0 $2 "" 2
  StrCpy $TSPathKey "$7$0"
  StrCpy $TSPathState "$3"
inspect_done:
  Pop $8
  Pop $7
  Pop $6
  Pop $5
  Pop $4
  Pop $3
  Pop $2
  Pop $1
  Pop $0
FunctionEnd

; Boundary-aware case-insensitive prefix match. $TSLeft contains $TSRight.
Function ${P}TSContainsPath
  Push $0
  Push $1
  StrCpy $TSContains "0"
  StrCmp $TSLeft "" contains_done
  StrCmp $TSRight "" contains_done
  StrCmp "$TSLeft" "$TSRight" contains_yes
  StrCpy $0 "$TSLeft\"
  StrLen $1 "$0"
  StrCpy $1 "$TSRight" $1
  StrCmp "$0" "$1" 0 contains_done
contains_yes:
  StrCpy $TSContains "1"
contains_done:
  Pop $1
  Pop $0
FunctionEnd

Function ${P}TSInspectSafeDirectory
  Push $0
  Push $1
  Push $2
  Call ${P}TSInspectPath
  StrCmp $TSPathState "-1" ts_safe_reject
  StrCmp $TSPathState "2" ts_safe_reject
  StrLen $0 "$TSPath"
  IntCmp $0 3 ts_safe_reject ts_safe_reject
  StrCpy $0 "$TSPath"
  StrCpy $1 "$TSPathKey"
  StrCpy $2 "$TSPathState"
  StrCpy $TSPath "$PROFILE"
  Call ${P}TSInspectPath
  StrCmp $TSPathState "1" 0 ts_safe_reject
  StrCpy $TSLeft "$1"
  StrCpy $TSRight "$TSPathKey"
  Call ${P}TSContainsPath
  StrCmp $TSContains "1" ts_safe_reject
  StrCpy $TSLeft "$TSPathKey\.tokenscope"
  StrCpy $TSRight "$1"
  Call ${P}TSContainsPath
  StrCmp $TSContains "1" ts_safe_reject
  StrCpy $TSPath "$WINDIR"
  Call ${P}TSInspectPath
  StrCmp $TSPathState "1" 0 ts_safe_reject
  StrCpy $TSLeft "$TSPathKey"
  StrCpy $TSRight "$1"
  Call ${P}TSContainsPath
  StrCmp $TSContains "1" ts_safe_reject
  !insertmacro TSForbidExactRoot "${P}" "$PROGRAMFILES"
  !insertmacro TSForbidExactRoot "${P}" "$PROGRAMFILES64"
  !insertmacro TSForbidExactRoot "${P}" "$LOCALAPPDATA"
  !insertmacro TSForbidExactRoot "${P}" "$APPDATA"
  !insertmacro TSForbidExactRoot "${P}" "$TEMP"
  StrCpy $TSPath "$0"
  StrCpy $TSPathKey "$1"
  StrCpy $TSPathState "$2"
  Goto ts_safe_done
ts_safe_reject:
  StrCpy $TSPathState "-1"
  StrCpy $TSPathKey ""
ts_safe_done:
  Pop $2
  Pop $1
  Pop $0
FunctionEnd

; Enumerate only beneath verified ordinary directories. The "empty" check
; rejects any entry. The "tree" check also rejects descendant reparse points
; so MyGo's recursive uninstaller cannot leave the registered directory.
Function ${P}TSCheckDirectoryEntries
  Push $0
  Push $1
  Push $2
  Push $3
  Push $4
  Push $5
  StrCpy $5 "$TSListDir"
  StrCpy $TSListOK "0"
  ; sizeof(WIN32_FIND_DATAW) with the two fixed UTF-16 filename arrays.
  System::Alloc 592
  Pop $0
  StrCmp $0 "0" list_done
  System::Call 'kernel32::FindFirstFileW(w "$5\*",p r0)p.r1 ?e'
  Pop $2
  StrCmp $1 "-1" 0 list_entry
  ; ERROR_FILE_NOT_FOUND is the only valid empty result for an existing dir.
  StrCmp $2 "2" 0 list_free
  StrCpy $TSListOK "1"
  Goto list_free
list_entry:
  System::Call '*$0(i.r3,i,i,i,i,i,i,i,i,i,i,&w260.r4)'
  StrCmp $4 "." list_next
  StrCmp $4 ".." list_next
  StrCmp $TSListMode "empty" list_close
  IntOp $2 $3 & 0x0400
  StrCmp $2 "0" 0 list_close
  IntOp $2 $3 & 0x0010
  StrCmp $2 "0" list_next
  StrCpy $TSListDir "$5\$4"
  Call ${P}TSCheckDirectoryEntries
  StrCmp $TSListOK "1" 0 list_close
  StrCpy $TSListOK "0"
list_next:
  System::Call 'kernel32::FindNextFileW(p r1,p r0)i.r2 ?e'
  Pop $3
  StrCmp $2 "0" 0 list_entry
  StrCmp $3 "18" 0 list_close
  StrCpy $TSListOK "1"
list_close:
  System::Call 'kernel32::FindClose(p r1)'
list_free:
  System::Free $0
list_done:
  StrCpy $TSListDir "$5"
  Pop $5
  Pop $4
  Pop $3
  Pop $2
  Pop $1
  Pop $0
FunctionEnd
!macroend

!insertmacro TSPathFunctions ""
!insertmacro TSPathFunctions "un."

; Tauri stored a quoted InstallLocation in some releases. This also handles
; the trailing space appended to a legacy Run command. Arguments are not
; stripped or interpreted as paths.
Function TSStripLegacyValue
  Exch $0
  Push $1
trim_left:
  StrCpy $1 $0 1
  StrCmp $1 " " 0 trim_right
  StrCpy $0 $0 "" 1
  Goto trim_left
trim_right:
  StrCpy $1 $0 1 -1
  StrCmp $1 " " 0 trim_quotes
  StrCpy $0 $0 -1
  Goto trim_right
trim_quotes:
  StrCpy $1 $0 1
  StrCmp $1 '"' 0 trim_done
  StrCpy $1 $0 1 -1
  StrCmp $1 '"' 0 trim_done
  StrCpy $0 $0 -1 1
trim_done:
  Pop $1
  Exch $0
FunctionEnd

Function TSReadInstallState
  Push $0
  Push $1
  ReadRegStr $TSNewVersion HKCU "${TS_NATIVE_UNINSTALL}" "DisplayVersion"
  ReadRegStr $TSOldVersion HKCU "${TS_OLD_UNINSTALL}" "DisplayVersion"
  ReadRegStr $TSNewDir HKCU "${TS_NATIVE_UNINSTALL}" "InstallLocation"
  StrCpy $TSNewPathKey ""
  ReadRegStr $0 HKCU "${TS_NATIVE_UNINSTALL}" "DisplayName"
  StrCmp $0 "TokenScope" 0 read_legacy
  StrCpy $TSPath "$TSNewDir"
  Call TSInspectSafeDirectory
  StrCmp $TSPathState "1" 0 read_legacy
  StrCpy $TSNewPathKey "$TSPathKey"
read_legacy:
  StrCpy $TSOldPathKey ""
  ReadRegStr $OldTauriDir HKCU "${TS_OLD_UNINSTALL}" "InstallLocation"
  Push "$OldTauriDir"
  Call TSStripLegacyValue
  Pop $OldTauriDir
  StrCmp "$OldTauriDir" "" 0 read_old_path
  ReadRegStr $OldTauriDir HKCU "${TS_OLD_APP}" ""
  Push "$OldTauriDir"
  Call TSStripLegacyValue
  Pop $OldTauriDir
  StrCmp "$OldTauriDir" "" read_done
read_old_path:
  StrCpy $TSPath "$OldTauriDir"
  Call TSInspectSafeDirectory
  StrCmp $TSPathState "-1" read_done
  StrCpy $OldTauriDir "$TSPath"
  StrCpy $TSOldPathKey "$TSPathKey"
  ; A real old entry still forbids selecting its path even if a native
  ; entry also exists. Only the native install's own hidden guard is exempt.
  StrCmp "$TSNewPathKey" "" read_done
  StrCmp "$TSOldPathKey" "$TSNewPathKey" 0 read_done
  ReadRegDWORD $0 HKCU "${TS_OLD_UNINSTALL}" "SystemComponent"
  StrCmp $0 "1" 0 read_done
  ReadRegStr $1 HKCU "${TS_OLD_UNINSTALL}" "DisplayName"
  StrCmp $1 "" 0 read_done
  StrCpy $OldTauriDir ""
  StrCpy $TSOldPathKey ""
read_done:
  Pop $1
  Pop $0
FunctionEnd

Function TSPreventDowngrade
  Push $0
  Push $1
  ; Published TokenScope release versions are numeric SemVer triples.
  StrCmp $TSNewVersion "" compare_legacy
  ${VersionCompare} "$TSNewVersion" "${TS_VERSION}" $0
  StrCmp $0 "1" abort_downgrade
compare_legacy:
  StrCmp $TSOldVersion "" compare_done
  ${VersionCompare} "$TSOldVersion" "${TS_VERSION}" $1
  StrCmp $1 "1" abort_downgrade
compare_done:
  Pop $1
  Pop $0
  Return
abort_downgrade:
  Pop $1
  Pop $0
  MessageBox MB_OK|MB_ICONSTOP "$(TSNewerInstalled)" /SD IDOK
  SetErrorLevel 2
  Abort
FunctionEnd

Function TSPathsOverlap
  Push $0
  StrCpy $TSOverlap "0"
  Call TSContainsPath
  StrCmp $TSContains "1" overlap_yes
  StrCpy $0 "$TSLeft"
  StrCpy $TSLeft "$TSRight"
  StrCpy $TSRight "$0"
  Call TSContainsPath
  StrCmp $TSContains "1" overlap_yes overlap_done
overlap_yes:
  StrCpy $TSOverlap "1"
overlap_done:
  Pop $0
FunctionEnd

Function TSIsEmptyDirectory
  StrCpy $TSListDir "$TSCandidatePath"
  StrCpy $TSListMode "empty"
  Call TSCheckDirectoryEntries
  StrCpy $TSDirectoryEmpty "$TSListOK"
FunctionEnd

Function TSValidateInstallTarget
  StrCpy $TSAllowed "0"
  StrCpy $TSPath "$INSTDIR"
  Call TSInspectSafeDirectory
  StrCmp $TSPathState "-1" validate_done
  StrCpy $TSCandidatePath "$TSPath"
  StrCpy $TSCandidateKey "$TSPathKey"
  StrCpy $TSLeft "$TSCandidateKey"
  StrCpy $TSRight "$TSOldPathKey"
  Call TSPathsOverlap
  StrCmp $TSOverlap "1" validate_done
  StrCmp $TSPathState "0" validate_accept
  StrCmp $TSCandidateKey "$TSNewPathKey" validate_owned
  Call TSIsEmptyDirectory
  StrCmp $TSDirectoryEmpty "1" validate_accept validate_done
validate_owned:
  ; A valid registered directory is still unsafe if a packaged resource
  ; or another descendant has since become a reparse point.
  StrCpy $TSListDir "$TSCandidatePath"
  StrCpy $TSListMode "tree"
  Call TSCheckDirectoryEntries
  StrCmp $TSListOK "1" 0 validate_done
  ; MyGo's OwnFolder performs a literal registry comparison. Use the
  ; already-verified registry spelling so its check does not append a
  ; subfolder for an existing native installation.
  StrCpy $TSCandidatePath "$TSNewDir"
validate_accept:
  StrCpy $TSAllowed "1"
validate_done:
FunctionEnd

Function TSPrepareLegacyCleanup
  Push $0
  StrCpy $TSLegacyState "0"
  StrCmp "$OldTauriDir" "" legacy_done
  StrCpy $TSPath "$OldTauriDir"
  Call TSInspectSafeDirectory
  StrCmp $TSPathState "-1" legacy_unsafe
  StrCmp $TSPathState "0" legacy_done
  StrCpy $OldTauriDir "$TSPath"
  StrCpy $TSPath "$OldTauriDir\resources"
  Call TSInspectPath
  StrCmp $TSPathState "-1" legacy_unsafe
  StrCmp $TSPathState "2" legacy_unsafe
  StrCpy $TSPath "$OldTauriDir\resources\terms.md"
  Call TSInspectPath
  StrCmp $TSPathState "-1" legacy_unsafe
  StrCmp $TSPathState "1" legacy_unsafe
  StrCpy $TSPath "$OldTauriDir\tokenscope.exe"
  Call TSInspectPath
  StrCmp $TSPathState "-1" legacy_unsafe
  StrCmp $TSPathState "1" legacy_unsafe
  StrCpy $0 "$TSPathState"
  StrCpy $TSPath "$OldTauriDir\uninstall.exe"
  Call TSInspectPath
  StrCmp $TSPathState "-1" legacy_unsafe
  StrCmp $TSPathState "1" legacy_unsafe
  StrCmp $0 "2" legacy_verified
  StrCmp $TSPathState "2" 0 legacy_done
legacy_verified:
  StrCpy $TSLegacyState "1"
  Goto legacy_done
legacy_unsafe:
  StrCpy $TSLegacyState "-1"
legacy_done:
  Pop $0
FunctionEnd

Function TSLocatePowerShell
  StrCpy $TSPowerShell "$WINDIR\Sysnative\WindowsPowerShell\v1.0\powershell.exe"
  IfFileExists "$TSPowerShell" ts_ps_done
  StrCpy $TSPowerShell "$SYSDIR\WindowsPowerShell\v1.0\powershell.exe"
  IfFileExists "$TSPowerShell" ts_ps_done
  StrCpy $TSPowerShell ""
ts_ps_done:
FunctionEnd

; MyGo creates a 32-bit Unicode installer, even for an amd64 payload.
; PROCESSENTRY32W has nine DWORD-sized fields followed by WCHAR[260].
!if ${NSIS_PTR_SIZE} != 4
  !error "Check PROCESSENTRY32W layout for this installer architecture"
!endif

; Only return a live handle for the exact image in the validated directory.
; Keep it open through the window check, so an exiting process cannot have its
; PID recycled for another application while we send the close request.
Function TSFindProcess
  System::Store S
  StrCpy $TSProcessStatus "error"
  StrCpy $TSProcessHandle 0
  System::Call 'kernel32::CreateToolhelp32Snapshot(i 2,i 0)p.r0'
  StrCmp $0 "-1" find_done
  System::Alloc 556
  Pop $1
  StrCmp $1 "0" find_close
  System::Call '*$1(i 556)'
  System::Call 'kernel32::Process32FirstW(p r0,p r1)i.r2'
  StrCmp $2 "0" find_free
find_entry:
  System::Call '*$1(i,i,i.r3,i,i,i,i,i,i,&w260.r4)'
  StrCmp $4 "tokenscope.exe" 0 find_next
  ; SYNCHRONIZE | PROCESS_QUERY_LIMITED_INFORMATION, never PROCESS_TERMINATE.
  System::Call 'kernel32::OpenProcess(i 0x101000,i 0,i r3)p.r5 ?e'
  Pop $6
  StrCmp $5 "0" 0 find_path
  ; ERROR_INVALID_PARAMETER: the PID vanished after taking the snapshot.
  StrCmp $6 "87" find_next find_free
find_path:
  System::Call 'kernel32::QueryFullProcessImageNameW(p r5,i 0,w .r4,*i ${NSIS_MAX_STRLEN})i.r2'
  StrCmp $2 "0" find_query_failed
  System::Call 'kernel32::CompareStringOrdinal(w r4,i -1,w "$TSProcessPath",i -1,i 1)i.r2'
  StrCmp $2 "0" find_query_failed
  StrCmp $2 "2" 0 find_skip
  System::Call 'kernel32::GetCurrentProcessId()i.r6'
  System::Call 'kernel32::ProcessIdToSessionId(i r6,*i .r7)i.r2'
  StrCmp $2 "0" find_query_failed
  System::Call 'kernel32::ProcessIdToSessionId(i r3,*i .r8)i.r2'
  StrCmp $2 "0" find_query_failed
  StrCmp $7 $8 0 find_query_failed
  StrCpy $TSProcessPID $3
  StrCpy $TSProcessHandle $5
  StrCpy $TSProcessStatus "found"
  Goto find_free
find_query_failed:
  System::Call 'kernel32::WaitForSingleObject(p r5,i 0)i.r2'
  StrCmp $2 "0" find_skip
  System::Call 'kernel32::CloseHandle(p r5)'
  Goto find_free
find_skip:
  System::Call 'kernel32::CloseHandle(p r5)'
find_next:
  System::Call 'kernel32::Process32NextW(p r0,p r1)i.r2 ?e'
  Pop $6
  StrCmp $2 "0" 0 find_entry
  ; Only ERROR_NO_MORE_FILES proves a complete scan.
  StrCmp $6 "18" 0 find_free
  StrCpy $TSProcessStatus "none"
find_free:
  System::Free $1
find_close:
  System::Call 'kernel32::CloseHandle(p r0)'
find_done:
  System::Store L
FunctionEnd

Function TSReleaseProcess
  System::Call 'kernel32::CloseHandle(p $TSProcessHandle)'
  StrCpy $TSProcessHandle 0
FunctionEnd

; Match the visible, unowned main window of the verified process. A hidden
; tray app, a cancelled close or a failed check must still block replacement.
Function TSRequestLegacyClose
  System::Store S
  StrCpy $TSProcessStatus "error"
  StrCpy $0 0
window_next:
  System::Call 'user32::FindWindowExW(p 0,p r0,p 0,p 0)p.r0'
  StrCmp $0 "0" window_wait
  System::Call 'user32::IsWindowVisible(p r0)i.r1'
  StrCmp $1 "0" window_next
  System::Call 'user32::GetWindow(p r0,i 4)p.r1'
  StrCmp $1 "0" 0 window_next
  System::Call 'user32::GetWindowThreadProcessId(p r0,*i .r1)i.r2'
  StrCmp $2 "0" window_next
  StrCmp $1 $TSProcessPID 0 window_next
  System::Call 'kernel32::WaitForSingleObject(p $TSProcessHandle,i 0)i.r2'
  StrCmp $2 "0" window_closed
  StrCmp $2 "258" 0 window_done
  System::Call 'user32::PostMessageW(p r0,i 0x0010,p 0,p 0)'
window_wait:
  System::Call 'kernel32::WaitForSingleObject(p $TSProcessHandle,i 8000)i.r2'
  StrCmp $2 "0" window_closed
  StrCmp $2 "258" 0 window_done
  StrCpy $TSProcessStatus "timeout"
  Goto window_done
window_closed:
  StrCpy $TSProcessStatus "closed"
window_done:
  System::Store L
FunctionEnd

Function TSCloseLegacy
  StrCmp $TSLegacyState "1" 0 old_close_done
  StrCpy $TSProcessPath "$OldTauriDir\tokenscope.exe"
  Call TSFindProcess
  StrCmp $TSProcessStatus "none" old_close_done
  StrCmp $TSProcessStatus "found" 0 old_close_error
  Call TSRequestLegacyClose
  Call TSReleaseProcess
  StrCmp $TSProcessStatus "timeout" old_close_timeout
  StrCmp $TSProcessStatus "closed" 0 old_close_error
  ; A second instance or a relaunch is not permission to overwrite the files.
  Call TSFindProcess
  StrCmp $TSProcessStatus "none" old_close_done
  StrCmp $TSProcessStatus "found" 0 old_close_error
  Call TSReleaseProcess
  SetErrorLevel 2107
  Goto old_close_blocked
old_close_timeout:
  SetErrorLevel 2106
  Goto old_close_blocked
old_close_error:
  SetErrorLevel 2108
old_close_blocked:
  MessageBox MB_OK|MB_ICONSTOP "$(TSStillRunning)" /SD IDOK
  Abort
old_close_done:
FunctionEnd

; MyGo v0.11.1's hidden application window handles ENDSESSION_CLOSEAPP
; independently of the visible window, tray and normal close preference.
; The session callback saves state and destroys MyGoApp, but leaves the
; GetMessage loop running. Wake only that verified thread after teardown
; so App.Run returns and TokenScope drains its workers and closes history.
Function TSRequestNativeExit
  System::Store S
  StrCpy $TSProcessStatus "error"
  StrCpy $0 0
  StrCpy $3 0
native_next:
  System::Call 'user32::FindWindowExW(p 0,p r0,w "MyGoApp",p 0)p.r0'
  StrCmp $0 "0" native_check
  System::Call 'user32::GetWindowThreadProcessId(p r0,*i .r1)i.r2'
  StrCmp $2 "0" native_next
  StrCmp $1 $TSProcessPID 0 native_next
  ; SYNCHRONIZE | THREAD_QUERY_LIMITED_INFORMATION
  System::Call 'kernel32::OpenThread(i 0x100800,i 0,i r2)p.r3'
  StrCmp $3 "0" native_check
  System::Call 'kernel32::GetProcessIdOfThread(p r3)i.r4'
  StrCmp $4 $TSProcessPID 0 native_check
  System::Call 'kernel32::WaitForSingleObject(p $TSProcessHandle,i 0)i.r4'
  StrCmp $4 "258" 0 native_check
  ; WM_QUERYENDSESSION, then WM_ENDSESSION only on positive acknowledgement.
  System::Call 'user32::SendMessageTimeoutW(p r0,i 0x0011,p 0,p 1,i 3,i 3000,*p .r5)p.r4'
  StrCmp $4 "0" native_check
  StrCmp $5 "1" 0 native_check
  System::Call 'user32::GetWindowThreadProcessId(p r0,*i .r1)i.r4'
  StrCmp $4 $2 0 native_check
  StrCmp $1 $TSProcessPID 0 native_check
  System::Call 'user32::SendMessageTimeoutW(p r0,i 0x0016,p 1,p 1,i 3,i 10000,*p .r5)p.r4'
  StrCmp $4 "0" native_check
  System::Call 'user32::IsWindow(p r0)i.r4'
  StrCmp $4 "0" 0 native_check
  System::Call 'kernel32::WaitForSingleObject(p r3,i 0)i.r4'
  StrCmp $4 "0" native_wait
  StrCmp $4 "258" 0 native_check
  System::Call 'user32::PostThreadMessageW(i r2,i 0x0012,p 0,p 0)i.r4'
  StrCmp $4 "0" native_check
native_wait:
  System::Call 'kernel32::WaitForSingleObject(p $TSProcessHandle,i 30000)i.r4'
  StrCmp $4 "258" 0 native_check
  StrCpy $TSProcessStatus "timeout"
  Goto native_done
native_check:
  System::Call 'kernel32::WaitForSingleObject(p $TSProcessHandle,i 0)i.r4'
  StrCmp $4 "0" 0 native_done
  System::Call 'kernel32::GetExitCodeProcess(p $TSProcessHandle,*i .r5)i.r4'
  StrCmp $4 "0" native_done
  StrCmp $5 "0" 0 native_done
  StrCpy $TSProcessStatus "closed"
native_done:
  StrCmp $3 "0" +2
  System::Call 'kernel32::CloseHandle(p r3)'
  System::Store L
FunctionEnd

Function TSCloseNative
  StrCmp $TSNewPathKey "" native_exit_done
  StrCmp $TSCandidateKey $TSNewPathKey 0 native_exit_done
  StrCpy $TSPath "$INSTDIR\tokenscope.exe"
  Call TSInspectPath
  StrCmp $TSPathState "0" native_exit_done
  StrCmp $TSPathState "2" 0 native_exit_error
  StrCpy $TSProcessPath "$TSPath"
  Call TSFindProcess
  StrCmp $TSProcessStatus "none" native_exit_done
  StrCmp $TSProcessStatus "found" 0 native_exit_error
  IfSilent native_exit_confirmed
  MessageBox MB_OKCANCEL|MB_ICONQUESTION "$(TSConfirmExit)" IDOK native_exit_confirmed
  Call TSReleaseProcess
  SetErrorLevel 1
  Abort
native_exit_confirmed:
  Call TSRequestNativeExit
  Call TSReleaseProcess
  StrCmp $TSProcessStatus "timeout" native_exit_timeout
  StrCmp $TSProcessStatus "closed" 0 native_exit_error
  Call TSFindProcess
  StrCmp $TSProcessStatus "none" native_exit_done
  StrCmp $TSProcessStatus "found" 0 native_exit_error
  Call TSReleaseProcess
  SetErrorLevel 2112
  Goto native_exit_blocked
native_exit_timeout:
  SetErrorLevel 2113
  Goto native_exit_blocked
native_exit_error:
  SetErrorLevel 2114
native_exit_blocked:
  MessageBox MB_OK|MB_ICONSTOP "$(TSExitFailed)" /SD IDOK
  Abort
native_exit_done:
FunctionEnd

Function TSCleanupLegacy
  Call TSPrepareLegacyCleanup
  StrCmp $TSLegacyState "-1" cleanup_failed
  StrCmp $TSLegacyState "1" 0 cleanup_done
  ClearErrors
  Delete "$OldTauriDir\tokenscope.exe"
  IfErrors cleanup_failed
  Delete "$OldTauriDir\uninstall.exe"
  IfErrors cleanup_failed
  Delete "$OldTauriDir\resources\terms.md"
  IfErrors cleanup_failed
  ; These calls do nothing if even one user file remains.
  RMDir "$OldTauriDir\resources"
  RMDir "$OldTauriDir"
  ClearErrors
cleanup_done:
  Return
cleanup_failed:
  MessageBox MB_OK|MB_ICONSTOP "$(TSMigrationWriteFailed)" /SD IDOK
  SetErrorLevel 2110
  Abort
FunctionEnd

Function TSCopyStartupApproval
  Push $0
  StrCpy $TSApprovalCopied "0"
  Call TSLocatePowerShell
  StrCmp $TSPowerShell "" approval_done
  ; Read the old binary state without interpreting it as a Run command.
  ; Preserve a Task Manager opt-out instead of enabling startup again.
  nsExec::Exec /TIMEOUT=10000 `"$TSPowerShell" -NoProfile -NonInteractive -Command "$$ErrorActionPreference='Stop'; try { $$k=[Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('${TS_APPROVED}',$$true); if($$k){ try { $$b=$$k.GetValue('${TS_LEGACY_NAME}'); if($$b -is [byte[]] -and $$b.Length -gt 0 -and ($$b[0] -band 1)){ $$k.SetValue('${TS_NATIVE_NAME}',$$b,[Microsoft.Win32.RegistryValueKind]::Binary) } else { $$k.DeleteValue('${TS_NATIVE_NAME}',$$false) } } finally { $$k.Dispose() } }; exit 0 } catch { exit 2 }"`
  Pop $0
  StrCmp $0 "0" 0 approval_done
  StrCpy $TSApprovalCopied "1"
approval_done:
  Pop $0
FunctionEnd

Function TSMigrateRun
  Push $0
  Push $1
  StrCmp "$OldTauriDir" "" run_done
  ClearErrors
  ReadRegStr $0 HKCU "${TS_RUN}" "${TS_LEGACY_NAME}"
  IfErrors run_done
  Push "$0"
  Call TSStripLegacyValue
  Pop $0
  StrCpy $TSPath "$0"
  Call TSInspectPath
  StrCmp $TSPathState "-1" run_done
  StrCmp $TSPathState "1" run_done
  StrCmp "$TSPath" "$OldTauriDir\tokenscope.exe" 0 run_done
  ClearErrors
  ReadRegStr $1 HKCU "${TS_RUN}" "${TS_NATIVE_NAME}"
  IfErrors run_check_absent
  StrCmp $1 '"$INSTDIR\tokenscope.exe" --mygo-opened-at-login' run_remove run_done
run_check_absent:
  ; A non-string registry value is still present. Only migrate when the
  ; native slot genuinely does not exist.
  System::Call 'advapi32::RegGetValueW(p 0x80000001,w "${TS_RUN}",w "${TS_NATIVE_NAME}",i 0xFFFF,p 0,p 0,*i 0)i.r1'
  StrCmp $1 "2" 0 run_done
  Call TSCopyStartupApproval
  StrCmp $TSApprovalCopied "1" 0 run_failed
  ClearErrors
  WriteRegStr HKCU "${TS_RUN}" "${TS_NATIVE_NAME}" '"$INSTDIR\tokenscope.exe" --mygo-opened-at-login'
  IfErrors run_failed
run_remove:
  DeleteRegValue HKCU "${TS_RUN}" "${TS_LEGACY_NAME}"
  DeleteRegValue HKCU "${TS_APPROVED}" "${TS_LEGACY_NAME}"
  ClearErrors
run_done:
  Pop $1
  Pop $0
  Return
run_failed:
  Pop $1
  Pop $0
  MessageBox MB_OK|MB_ICONSTOP "$(TSMigrationWriteFailed)" /SD IDOK
  SetErrorLevel 2109
  Abort
FunctionEnd

Function TSRefreshLegacyShortcuts
  Push $0
  StrCmp $TSLegacyState "1" 0 shortcut_done
  Call TSLocatePowerShell
  StrCmp $TSPowerShell "" shortcut_done
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_LEGACY_EXE",w "$OldTauriDir\tokenscope.exe")'
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_NATIVE_EXE",w "$INSTDIR\tokenscope.exe")'
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_LEGACY_DESKTOP",w "$DESKTOP\TokenScope.lnk")'
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_LEGACY_MENU",w "$SMPROGRAMS\TokenScope\TokenScope.lnk")'
  ; MyGo already replaced the standard Start-menu link. Retarget an
  ; existing app-owned desktop link and drop an exact legacy duplicate.
  nsExec::Exec /TIMEOUT=10000 `"$TSPowerShell" -NoProfile -NonInteractive -Command "$$ErrorActionPreference='Stop'; try { $$w=New-Object -ComObject WScript.Shell; foreach($$p in @($$env:TOKENSCOPE_LEGACY_DESKTOP,$$env:TOKENSCOPE_LEGACY_MENU)){if(![IO.File]::Exists($$p)){continue}; if([IO.File]::GetAttributes($$p) -band [IO.FileAttributes]::ReparsePoint){continue}; $$l=$$w.CreateShortcut($$p); if(![string]::Equals($$l.TargetPath,$$env:TOKENSCOPE_LEGACY_EXE,[StringComparison]::OrdinalIgnoreCase)){continue}; if($$p -eq $$env:TOKENSCOPE_LEGACY_MENU){[IO.File]::Delete($$p)}else{$$l.TargetPath=$$env:TOKENSCOPE_NATIVE_EXE; $$l.WorkingDirectory=[IO.Path]::GetDirectoryName($$l.TargetPath); $$l.Save()}}; exit 0 } catch { exit 2 }"`
  Pop $0
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_LEGACY_EXE",p 0)'
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_NATIVE_EXE",p 0)'
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_LEGACY_DESKTOP",p 0)'
  System::Call 'kernel32::SetEnvironmentVariableW(w "TOKENSCOPE_LEGACY_MENU",p 0)'
  StrCmp $0 "0" shortcut_done
  DetailPrint "The old shortcut could not be migrated."
shortcut_done:
  Pop $0
FunctionEnd

Function TSRemoveLegacyLocationValue
  StrCmp $TSLegacyState "1" 0 old_location_done
  ReadRegStr $TSPath HKCU "${TS_OLD_APP}" ""
  Push "$TSPath"
  Call TSStripLegacyValue
  Pop $TSPath
  Call TSInspectSafeDirectory
  StrCmp $TSPathState "-1" old_location_done
  StrCmp "$TSPathKey" "$TSOldPathKey" 0 old_location_done
  DeleteRegValue HKCU "${TS_OLD_APP}" ""
  ClearErrors
old_location_done:
FunctionEnd

!ifndef TS_NATIVE_LICENSE_PAGE
  !error "Build the Windows installer with scripts/build_installer.ps1"
!endif

LangString TSConsentCheckbox ${LANG_ENGLISH} "I have read and agree to the Privacy Policy and License Agreement."
LangString TSConsentCheckbox ${LANG_SIMPCHINESE} "我已阅读并同意《隐私政策》和《用户许可协议》"
LangString TSConsentRead ${LANG_ENGLISH} "Read both agreements. The Simplified Chinese text is authoritative."
LangString TSConsentRead ${LANG_SIMPCHINESE} "请阅读以下《隐私政策》和《用户许可协议》。"
LangString TSConsentContinue ${LANG_ENGLISH} "To continue, select the checkbox below and click Next."
LangString TSConsentContinue ${LANG_SIMPCHINESE} "如同意以上两份协议，请勾选下方选项，然后单击「下一步」。"

; Build into a fresh compiler temporary file so a stale helper cannot ship.
!tempfile TS_CONSENT_FILE
!system 'go build -C "${__FILEDIR__}\.." -tags mygo_nowebview,mygo_noinspector -ldflags "-s -w -H windowsgui" -o "${TS_CONSENT_FILE}" ./cmd/installer-consent' = 0

LangString TSConsentReadFailed ${LANG_ENGLISH} "Could not check the agreements. Check your settings and try again."
LangString TSConsentReadFailed ${LANG_SIMPCHINESE} "无法检查协议确认状态，请检查配置文件后重试。"
LangString TSConsentWriteFailed ${LANG_ENGLISH} "TokenScope was installed, but your acceptance could not be verified. Retry saving, or cancel to exit without launching."
LangString TSConsentWriteFailed ${LANG_SIMPCHINESE} "TokenScope 已安装，未能确认协议已保存。请重试，或取消并退出，稍后手动打开应用。"
LangString TSConsentLost ${LANG_ENGLISH} "TokenScope was installed. Check your agreement status when you next open the app."
LangString TSConsentLost ${LANG_SIMPCHINESE} "TokenScope 已安装。请手动打开应用，重新检查协议确认状态。"

Var TSConsentProcess
Var TSConsentReady
Var TSConsentCommit
Var TSConsentCancel
Var TSConsentFailed
Var TSConsentNeedsReview
Var TSConsentAccept
Var TSConsentPageRequired
Var TSConsentAccepted

Function TSConsentPagePre
  ; Back from the directory invalidates the previous Next. The native page
  ; retains its checkbox state, which must pass the leave check again.
  StrCpy $TSConsentAccepted "0"
  StrCmp $TSConsentPageRequired "1" +2
  Abort
FunctionEnd

Function TSConsentPageLeave
  GetDlgItem $0 $mui.LicensePage 1034
  SendMessage $0 ${BM_GETCHECK} 0 0 $1
  StrCmp $1 ${BST_CHECKED} +2
  Abort
  StrCpy $TSConsentAccepted "1"
FunctionEnd

!macro TSCloseHandle VAR
  StrCmp $${VAR} "" close_${VAR}_done
  System::Call 'kernel32::CloseHandle(p $${VAR})'
  StrCpy $${VAR} ""
close_${VAR}_done:
!macroend

Function TSReleaseConsent
  StrCmp $TSConsentProcess "" release_events
  System::Call 'kernel32::SetEvent(p $TSConsentCancel)'
  System::Call 'kernel32::WaitForSingleObject(p $TSConsentProcess, i 5000)'
  !insertmacro TSCloseHandle TSConsentProcess
release_events:
  !insertmacro TSCloseHandle TSConsentReady
  !insertmacro TSCloseHandle TSConsentCommit
  !insertmacro TSCloseHandle TSConsentCancel
  !insertmacro TSCloseHandle TSConsentFailed
  !insertmacro TSCloseHandle TSConsentNeedsReview
  !insertmacro TSCloseHandle TSConsentAccept
FunctionEnd

Function .onGUIEnd
  Call TSReleaseConsent
FunctionEnd

Function TSBeginConsent
  InitPluginsDir
  ClearErrors
  File "/oname=$PLUGINSDIR\ts-consent.exe" "${TS_CONSENT_FILE}"
  IfErrors review_abort
review_start:
  ; Only this child duplicates the unnamed events from its parent. Neither
  ; a settings path nor permission to accept is passed on the command line.
  System::Call 'kernel32::CreateEventW(p 0,i 1,i 0,p 0)p.r0'
  StrCpy $TSConsentReady $0
  StrCmp $0 0 review_error
  System::Call 'kernel32::CreateEventW(p 0,i 0,i 0,p 0)p.r0'
  StrCpy $TSConsentCommit $0
  StrCmp $0 0 review_error
  System::Call 'kernel32::CreateEventW(p 0,i 1,i 0,p 0)p.r0'
  StrCpy $TSConsentCancel $0
  StrCmp $0 0 review_error
  System::Call 'kernel32::CreateEventW(p 0,i 0,i 0,p 0)p.r0'
  StrCpy $TSConsentFailed $0
  StrCmp $0 0 review_error
  System::Call 'kernel32::CreateEventW(p 0,i 1,i 0,p 0)p.r0'
  StrCpy $TSConsentNeedsReview $0
  StrCmp $0 0 review_error
  System::Call 'kernel32::CreateEventW(p 0,i 0,i 0,p 0)p.r0'
  StrCpy $TSConsentAccept $0
  StrCmp $0 0 review_error
  ; STARTUPINFOW and PROCESS_INFORMATION for the 32-bit NSIS host.
  System::Call '*(i 68,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0,i 0)p.r1'
  System::Call '*(p 0,p 0,i 0,i 0)p.r2'
  System::Call 'kernel32::CreateProcessW(w "$PLUGINSDIR\ts-consent.exe",w "ts-consent.exe $TSConsentReady $TSConsentCommit $TSConsentCancel $TSConsentFailed $TSConsentNeedsReview $TSConsentAccept",p 0,p 0,i 0,i 0,p 0,w "$PLUGINSDIR",p r1,p r2)i.r0'
  System::Call '*$2(p .r3,p .r4)'
  System::Free $1
  System::Free $2
  StrCmp $0 0 review_error
  StrCpy $TSConsentProcess $3
  System::Call 'kernel32::CloseHandle(p r4)'
  ; Only a successful check of the current pair can skip the page.
  System::Call '*(p $TSConsentProcess,p $TSConsentReady,p $TSConsentNeedsReview)p.r1'
  System::Call 'kernel32::WaitForMultipleObjects(i 3,p r1,i 0,i 30000)i.r0'
  System::Free $1
  StrCpy $TSConsentPageRequired "0"
  StrCmp $0 1 review_done
  StrCmp $0 2 0 review_error
  StrCpy $TSConsentPageRequired "1"
  Return
review_error:
  Call TSReleaseConsent
  MessageBox MB_RETRYCANCEL|MB_ICONSTOP "$(TSConsentReadFailed)" IDRETRY review_start
review_abort:
  SetErrorLevel 2115
  Abort
review_done:
  ; Require an independent acknowledgement after the durable read-back.
  System::Call 'kernel32::ResetEvent(p $TSConsentReady)i.r0'
  StrCmp $0 0 review_error
FunctionEnd
!delfile "${TS_CONSENT_FILE}"
!undef TS_CONSENT_FILE

Function TSRequireConsent
  IfSilent consent_ok
  StrCmp $TSConsentPageRequired "0" consent_alive
  StrCmp $TSConsentAccepted "1" 0 consent_error
  System::Call 'kernel32::SetEvent(p $TSConsentAccept)i.r0'
  StrCmp $0 0 consent_error
  System::Call '*(p $TSConsentProcess,p $TSConsentReady)p.r1'
  System::Call 'kernel32::WaitForMultipleObjects(i 2,p r1,i 0,i 30000)i.r0'
  System::Free $1
  StrCmp $0 1 0 consent_error
  System::Call 'kernel32::ResetEvent(p $TSConsentReady)i.r0'
  StrCmp $0 0 consent_error
consent_alive:
  System::Call 'kernel32::WaitForSingleObject(p $TSConsentProcess,i 0)i.r0'
  StrCmp $0 258 consent_ok
consent_error:
  Call TSReleaseConsent
  MessageBox MB_OK|MB_ICONSTOP "$(TSConsentReadFailed)"
  SetErrorLevel 2115
  Abort
consent_ok:
FunctionEnd

Function TSCommitConsent
  IfSilent save_done
save_request:
  System::Call 'kernel32::SetEvent(p $TSConsentCommit)i.r0'
  StrCmp $0 0 save_lost
  System::Call '*(p $TSConsentProcess,p $TSConsentFailed)p.r1'
  System::Call 'kernel32::WaitForMultipleObjects(i 2,p r1,i 0,i 30000)i.r0'
  System::Free $1
  StrCmp $0 1 save_retry
  StrCmp $0 0 0 save_lost
  System::Call 'kernel32::GetExitCodeProcess(p $TSConsentProcess,*i .r1)i.r0'
  StrCmp $0 0 save_lost
  StrCmp $1 0 0 save_lost
  System::Call 'kernel32::WaitForSingleObject(p $TSConsentReady,i 0)i.r0'
  StrCmp $0 0 0 save_lost
  Call TSReleaseConsent
  Goto save_done
save_retry:
  MessageBox MB_RETRYCANCEL|MB_ICONSTOP "$(TSConsentWriteFailed)" IDRETRY save_request
  Goto save_abort
save_lost:
  MessageBox MB_OK|MB_ICONSTOP "$(TSConsentLost)"
save_abort:
  Call TSReleaseConsent
  SetErrorLevel 2116
  Abort
save_done:
FunctionEnd

!macro customInit
  Call TSReadInstallState
  Call TSPreventDowngrade
  IfSilent ts_init_silent
  Call TSBeginConsent
  Goto ts_init_done
ts_init_silent:
  Call TSValidateInstallTarget
  StrCmp $TSAllowed "1" ts_init_done
  MessageBox MB_OK|MB_ICONSTOP "$(TSUnsafeDirectory)" /SD IDOK
  SetErrorLevel 2101
  Abort
ts_init_done:
!macroend

Function .onVerifyInstDir
  Call TSValidateInstallTarget
  StrCmp $TSAllowed "1" verify_done
  Abort
verify_done:
FunctionEnd

; The upstream include appears before the main install section. This
; always-selected section checks the final directory, after interactive
; edits or /D=, but before OwnFolder, copied files and registration.
Section "-TokenScopeGuard"
  SectionIn RO
  Call TSReadInstallState
  Call TSPreventDowngrade
  Call TSValidateInstallTarget
  StrCmp $TSAllowed "1" ts_final_candidate
  MessageBox MB_OK|MB_ICONSTOP "$(TSUnsafeDirectory)" /SD IDOK
  SetErrorLevel 2102
  Abort
ts_final_candidate:
  StrCpy $INSTDIR "$TSCandidatePath"
  Call TSPrepareLegacyCleanup
  StrCmp $TSLegacyState "-1" 0 ts_final_close
  MessageBox MB_OK|MB_ICONSTOP "$(TSUnsafeLegacy)" /SD IDOK
  SetErrorLevel 2103
  Abort
ts_final_close:
  Call TSRequireConsent
  Call TSCloseNative
  Call TSCloseLegacy
SectionEnd

!macro customInstall
  Call TSMigrateRun
  Call TSRefreshLegacyShortcuts
  Call TSRemoveLegacyLocationValue
  Call TSCleanupLegacy
  ; v0.1.0 did not set allowDowngrades=false. v0.2.0 through v0.11.0
  ; honor the guard on the interactive maintenance page. Historical
  ; Tauri CLI <= 2.12.1 skips the comparison in /S (upstream #16221).
  ClearErrors
  WriteRegDWORD HKCU "${TS_OLD_UNINSTALL}" "SystemComponent" 1
  WriteRegStr HKCU "${TS_OLD_UNINSTALL}" "DisplayVersion" "${TS_VERSION}"
  WriteRegStr HKCU "${TS_OLD_UNINSTALL}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "${TS_OLD_UNINSTALL}" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  IfErrors ts_install_failed
  DeleteRegValue HKCU "${TS_OLD_UNINSTALL}" "DisplayName"
  DeleteRegValue HKCU "${TS_OLD_UNINSTALL}" "QuietUninstallString"
  ClearErrors
  Goto ts_install_done
ts_install_failed:
  MessageBox MB_OK|MB_ICONSTOP "$(TSMigrationWriteFailed)" /SD IDOK
  SetErrorLevel 2111
  Abort
ts_install_done:
  Call TSCommitConsent
!macroend

Function un.TSVerifyOwnedTree
  StrCpy $TSListDir "$TSPath"
  StrCpy $TSListMode "tree"
  Call un.TSCheckDirectoryEntries
FunctionEnd

Function un.onInit
  ReadRegStr $TSPath HKCU "${TS_NATIVE_UNINSTALL}" "InstallLocation"
  Call un.TSInspectSafeDirectory
  StrCmp $TSPathState "1" 0 un_invalid_target
  StrCpy $TSUninstallKey "$TSPathKey"
  StrCpy $TSPath "$INSTDIR"
  Call un.TSInspectSafeDirectory
  StrCmp $TSPathState "1" 0 un_invalid_target
  StrCmp "$TSPathKey" "$TSUninstallKey" 0 un_invalid_target
  Call un.TSVerifyOwnedTree
  StrCmp $TSListOK "1" 0 un_invalid_target
  StrCpy $INSTDIR "$TSPath"
  Return
un_invalid_target:
  MessageBox MB_OK|MB_ICONSTOP "$(TSUnsafeUninstall)" /SD IDOK
  SetErrorLevel 2
  Abort
FunctionEnd

; Check once more when leaving confirmation, before the upstream uninstaller
; deletes registration or recursively removes the actual $INSTDIR.
Section "un.-TokenScopeGuard"
  SectionIn RO
  StrCpy $TSPath "$INSTDIR"
  Call un.TSInspectSafeDirectory
  StrCmp $TSPathState "1" 0 un_final_invalid
  StrCmp "$TSPathKey" "$TSUninstallKey" 0 un_final_invalid
  Call un.TSVerifyOwnedTree
  StrCmp $TSListOK "1" un_final_done
un_final_invalid:
  MessageBox MB_OK|MB_ICONSTOP "$(TSUnsafeUninstall)" /SD IDOK
  SetErrorLevel 2
  Abort
un_final_done:
SectionEnd

!macro customUnInstall
  ; Preserve an actually reinstalled historical v0.1.0. Remove our hidden
  ; guard and obsolete legacy startup state only when this app still owns it.
  ReadRegDWORD $0 HKCU "${TS_OLD_UNINSTALL}" "SystemComponent"
  StrCmp $0 "1" 0 ts_uninstall_done
  ReadRegStr $0 HKCU "${TS_OLD_UNINSTALL}" "InstallLocation"
  StrCmp "$0" "$INSTDIR" 0 ts_uninstall_done
  ReadRegStr $0 HKCU "${TS_OLD_UNINSTALL}" "DisplayName"
  StrCmp $0 "" 0 ts_uninstall_done
  DeleteRegKey HKCU "${TS_OLD_UNINSTALL}"
  DeleteRegValue HKCU "${TS_RUN}" "${TS_LEGACY_NAME}"
  DeleteRegValue HKCU "${TS_APPROVED}" "${TS_LEGACY_NAME}"
ts_uninstall_done:
  DeleteRegKey /ifempty HKCU "${TS_OLD_APP}"
  ClearErrors
!macroend
