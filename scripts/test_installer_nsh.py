"""Fail-closed attachment contracts for the original MyGo NSIS template."""

from pathlib import Path
import re
import shlex
import unittest


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "build" / "installer.nsh"


class HookSource(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.raw = SCRIPT.read_text(encoding="utf-8")
        cls.code = "\n".join(
            line for line in cls.raw.splitlines() if not line.lstrip().startswith(";")
        )

    def block(self, start, end="FunctionEnd"):
        match = re.search(
            rf"^{re.escape(start)}[^\n]*\n(?P<body>.*?)^{re.escape(end)}\b",
            self.code,
            re.MULTILINE | re.DOTALL,
        )
        self.assertIsNotNone(match, f"missing installer block {start}")
        return match["body"]

    def ordered(self, body, *commands):
        cursor = 0
        for command in commands:
            i = body.find(command, cursor)
            self.assertGreaterEqual(i, cursor, f"missing/out of order: {command}")
            cursor = i + len(command)

class InstallerHooks(HookSource):
    def test_license_is_a_native_page_with_no_secondary_dialog(self):
        page = SCRIPT.with_name("installer-license.nsh").read_text(encoding="utf-8")
        self.ordered(page, "!define MUI_LICENSEPAGE_CHECKBOX\n",
                     'MUI_LICENSEPAGE_CHECKBOX_TEXT "$(TSConsentCheckbox)"',
                     'MUI_LICENSEPAGE_BUTTON "$(^NextBtn)"', "!insertmacro MUI_PAGE_LICENSE")
        self.assertEqual(page.count("!insertmacro MUI_PAGE_LICENSE"), 1)
        self.assertIn("我已阅读并同意《隐私政策》和《用户许可协议》", self.code)
        self.assertIn("!ifndef TS_NATIVE_LICENSE_PAGE", self.code)
        self.ordered(self.block("Function TSConsentPageLeave"), "BM_GETCHECK", "BST_CHECKED", "Abort")
        self.ordered(self.block("Function TSRequireConsent"), "$TSConsentAccepted", "SetEvent(p $TSConsentAccept", "WaitForMultipleObjects")
        helper = (ROOT / "cmd/installer-consent/main_windows.go").read_text(encoding="utf-8")
        self.assertNotIn("mygo", helper)
        self.assertNotIn("prompt(", helper)

    def test_paired_consent_lives_only_until_install_succeeds(self):
        init = self.block("!macro customInit", "!macroend")
        self.ordered(init, "Call TSPreventDowngrade", "IfSilent", "Call TSBeginConsent")
        self.ordered(self.block('Section "-TokenScopeGuard"', "SectionEnd"),
                     "Call TSRequireConsent", "Call TSCloseNative", "Call TSCloseLegacy")
        self.ordered(self.block("!macro customInstall", "!macroend"),
                     "Call TSCleanupLegacy", "ts_install_done:", "Call TSCommitConsent")
        self.assertIn("Call TSReleaseConsent", self.block("Function .onGUIEnd"))
        self.assertNotIn("settings.toml", self.code)
        self.assertNotIn("/ACCEPT", self.code)
        self.assertIn("cmd/installer-consent", self.code)
        self.assertIn("mygo_nowebview,mygo_noinspector", self.code)

    def test_preprocessor_does_not_redefine_installer_constants(self):
        names = re.findall(r"(?m)^!define (TS_\w+)\b", self.code)
        self.assertEqual(len(names), len(set(names)))

    def test_version_only_comes_from_mygo_and_both_keys_prevent_downgrades(self):
        self.assertIn(
            r'''!searchparse /file "${__FILEDIR__}\..\mygo.json" '"version": "' TS_VERSION '"' '''.rstrip(),
            self.code,
        )
        check = self.block("Function TSReadInstallState")
        for key in ("${TS_NATIVE_UNINSTALL}", "${TS_OLD_UNINSTALL}"):
            self.assertRegex(
                check,
                r'(?m)^  ReadRegStr \$\S+ HKCU "' + re.escape(key) + r'" "DisplayVersion"$',
            )
        version_guard = self.block("Function TSPreventDowngrade")
        self.assertIn(r'${VersionCompare}', version_guard)
        self.assertIn(r'${TS_VERSION}', version_guard)
        self.assertIn("Abort", version_guard)
        self.ordered(
            self.block("!macro customInit", "!macroend"),
            "Call TSReadInstallState",
            "Call TSPreventDowngrade",
            "IfSilent",
            "Call TSValidateInstallTarget",
            "Abort",
        )
        self.assertRegex(self.raw, r"v0\.1\.0.*allowDowngrades")

    def test_interactive_and_silent_share_the_hard_final_path_gate(self):
        ui = self.block("Function .onVerifyInstDir")
        self.ordered(ui, "Call TSValidateInstallTarget", 'StrCmp $TSAllowed "1"', "Abort")
        section = self.block('Section "-TokenScopeGuard"', "SectionEnd")
        self.ordered(
            section,
            "Call TSValidateInstallTarget",
            'StrCmp $TSAllowed "1"',
            "Abort",
            "Call TSPrepareLegacyCleanup",
            "Call TSCloseNative",
            "Call TSCloseLegacy",
        )
        self.assertNotRegex(section, r"(?m)^\s*(?:File|WriteReg\w+|Delete\w*|RMDir|SetOutPath)\b")
        self.assertNotIn("Call OwnFolder", self.code)
        self.assertNotRegex(self.code, r'(?m)^\s*StrCpy \$INSTDIR "?\$OldTauriDir\b')

    def test_directory_walk_rejects_reparse_points_before_descending(self):
        walk = self.block("Function ${P}TSInspectPath")
        self.ordered(
            walk,
            "QueryDosDeviceW",
            "GetFullPathNameW",
            "inspect_component:",
            "GetFileAttributesW",
            "0x0400",
            "GetLongPathNameW",
            "Goto inspect_component",
        )
        self.assertIn('StrCmp $6 "2"', walk)
        self.assertIn('StrCmp $6 "3"', walk)
        self.assertIn(r'"\Device\"', walk)
        self.assertNotIn("GetFullPathName $", walk)
        self.assertIn('StrCpy $TSPathState "-1"', walk)

    def test_protects_user_storage_and_rejects_legacy_or_unknown_nonempty_target(self):
        paths = self.block("Function ${P}TSInspectSafeDirectory")
        self.assertIn("$PROFILE", paths)
        self.assertIn(r"\.tokenscope", paths)
        self.assertIn("Call ${P}TSContainsPath", paths)
        validate = self.block("Function TSValidateInstallTarget")
        self.ordered(
            validate,
            "Call TSInspectSafeDirectory",
            'StrCmp $TSPathState "-1"',
            'StrCpy $TSRight "$TSOldPathKey"',
            "Call TSPathsOverlap",
            'StrCmp $TSOverlap "1"',
            'StrCmp $TSCandidateKey "$TSNewPathKey"',
            "Call TSIsEmptyDirectory",
            'StrCmp $TSDirectoryEmpty "1"',
        )

    def test_legacy_cleanup_preflights_all_three_files_and_only_deletes_allowlist(self):
        prepare = self.block("Function TSPrepareLegacyCleanup")
        self.ordered(
            prepare,
            "Call TSInspectSafeDirectory",
            r'StrCpy $TSPath "$OldTauriDir\resources"',
            "Call TSInspectPath",
        )
        for file in ("tokenscope.exe", "uninstall.exe", r"resources\terms.md"):
            self.assertIn(rf'"$OldTauriDir\{file}"', prepare)
        cleanup = self.block("Function TSCleanupLegacy")
        self.ordered(cleanup, "Call TSPrepareLegacyCleanup", "Delete ")
        self.assertEqual(
            set(re.findall(r'(?m)^  Delete "([^"\r\n]+)"$', cleanup)),
            {
                r"$OldTauriDir\tokenscope.exe",
                r"$OldTauriDir\uninstall.exe",
                r"$OldTauriDir\resources\terms.md",
            },
        )
        self.assertEqual(
            re.findall(r'(?m)^  RMDir ("[^"\r\n]+")$', cleanup),
            [r'"$OldTauriDir\resources"', '"$OldTauriDir"'],
        )
        self.assertNotRegex(self.code, r"(?im)^\s*RMDir\s+/r\b")
        self.assertNotRegex(self.code, r'(?im)^\s*Delete[^\n]*\*')

    def test_existing_legacy_process_gets_path_scoped_graceful_close(self):
        find = self.block("Function TSFindProcess")
        self.ordered(
            find, "CreateToolhelp32Snapshot", "Process32FirstW", '"tokenscope.exe"',
            "OpenProcess", "QueryFullProcessImageNameW", "CompareStringOrdinal",
            '"$TSProcessPath"', "ProcessIdToSessionId", "ProcessIdToSessionId",
            "StrCmp $7 $8", "Process32NextW", "System::Free", "CloseHandle",
        )
        request = self.block("Function TSRequestLegacyClose")
        self.ordered(request, "FindWindowExW", "IsWindowVisible", "GetWindowThreadProcessId",
                     "$TSProcessPID", "WaitForSingleObject", "PostMessageW", "0x0010")
        close = self.block("Function TSCloseLegacy")
        self.ordered(close, r'StrCpy $TSProcessPath "$OldTauriDir\tokenscope.exe"',
                     "Call TSFindProcess", "Call TSRequestLegacyClose",
                     "Call TSFindProcess", "Abort")
        self.assertNotRegex(find + request + close, r"(?i)TerminateProcess|Stop-Process|taskkill|Call CloseApp|powershell|nsExec")

    def test_native_exit_waits_for_mygo_teardown_and_successful_process_exit(self):
        request = self.block("Function TSRequestNativeExit")
        self.ordered(request, 'FindWindowExW(p 0,p r0,w "MyGoApp"', "GetWindowThreadProcessId",
                     "$TSProcessPID", "OpenThread", "GetProcessIdOfThread", "$TSProcessPID",
                     "SendMessageTimeoutW(p r0,i 0x0011,p 0,p 1", 'StrCmp $5 "1"',
                     "GetWindowThreadProcessId", "StrCmp $4 $2", "$TSProcessPID",
                     "SendMessageTimeoutW(p r0,i 0x0016,p 1,p 1", "IsWindow(p r0)",
                     "WaitForSingleObject(p r3", "PostThreadMessageW(i r2,i 0x0012",
                     "WaitForSingleObject(p $TSProcessHandle,i 30000)", "GetExitCodeProcess",
                     'StrCmp $5 "0"', 'StrCpy $TSProcessStatus "closed"', "CloseHandle(p r3)")
        self.assertNotRegex(request + self.block("Function TSCloseNative"),
                            r"(?i)0x0010|IsWindowVisible|TerminateProcess|Stop-Process|taskkill|Call CloseApp")

    def test_install_failure_codes_preserve_downgrade_and_distinguish_guard_stages(self):
        self.ordered(self.block("Function TSPreventDowngrade"), "SetErrorLevel 2\n", "Abort")
        self.ordered(self.block("!macro customInit", "!macroend"), "SetErrorLevel 2101", "Abort")
        self.ordered(
            self.block('Section "-TokenScopeGuard"', "SectionEnd"),
            "SetErrorLevel 2102", "Abort", "Call TSPrepareLegacyCleanup", "SetErrorLevel 2103", "Abort",
        )
        self.ordered(self.block("Function TSMigrateRun"), "SetErrorLevel 2109", "Abort")
        self.ordered(self.block("Function TSCleanupLegacy"), "SetErrorLevel 2110", "Abort")
        self.ordered(self.block("!macro customInstall", "!macroend"), "SetErrorLevel 2111", "Abort")

    def test_hidden_guard_preserves_single_visible_uninstall_entry(self):
        install = self.block("!macro customInstall", "!macroend")
        self.assertRegex(
            install, r'(?m)^  WriteRegDWORD HKCU "\$\{TS_OLD_UNINSTALL\}" "SystemComponent" 1$'
        )
        for name in ("DisplayVersion", "InstallLocation", "UninstallString"):
            self.assertIn(f'WriteRegStr HKCU "${{TS_OLD_UNINSTALL}}" "{name}"', install)
        self.assertIn(r'DeleteRegValue HKCU "${TS_OLD_UNINSTALL}" "DisplayName"', install)
        self.assertNotRegex(install, r'(?im)^\s*WriteRegStr.*"DisplayName"')
        self.assertIn("Call TSCleanupLegacy", install)

    def test_run_migration_preserves_existing_native_and_task_manager_choice(self):
        run = self.block("Function TSMigrateRun")
        self.ordered(
            run,
            r'ReadRegStr $0 HKCU "${TS_RUN}" "${TS_LEGACY_NAME}"',
            r'ReadRegStr $1 HKCU "${TS_RUN}" "${TS_NATIVE_NAME}"',
            "IfErrors",
            "Call TSCopyStartupApproval",
            r'WriteRegStr HKCU "${TS_RUN}" "${TS_NATIVE_NAME}"',
            "--mygo-opened-at-login",
            "IfErrors",
            r'DeleteRegValue HKCU "${TS_RUN}" "${TS_LEGACY_NAME}"',
        )
        self.assertIn("Call TSMigrateRun", self.block("!macro customInstall", "!macroend"))

    def test_uninstall_revalidates_actual_root_before_the_template_can_delete(self):
        init = self.block("Function un.onInit")
        self.ordered(
            init,
            r'ReadRegStr',
            r'"${TS_NATIVE_UNINSTALL}" "InstallLocation"',
            "Call un.TSInspectSafeDirectory",
            'StrCpy $TSPath "$INSTDIR"',
            "Call un.TSInspectSafeDirectory",
            "Abort",
        )
        self.assertIn("Call un.TSVerifyOwnedTree", init)
        hook = self.block("!macro customUnInstall", "!macroend")
        self.assertIn(r'DeleteRegKey HKCU "${TS_OLD_UNINSTALL}"', hook)
        self.assertIn(r'DeleteRegKey /ifempty HKCU "${TS_OLD_APP}"', hook)
        self.assertIn(r'DeleteRegValue HKCU "${TS_RUN}" "${TS_LEGACY_NAME}"', hook)


class ScriptAbort(RuntimeError):
    pass


class GuardMachine:
    """Run the hook's actual branches with in-memory filesystem and registry.

    Instrument the Win32 probes rather than invoking them or the installer.
    Reject unknown instructions so that a changed hook cannot silently stop
    being simulated at the safety boundary.
    """

    def __init__(self, suite, paths, *, registry=None, empty=True, tree=True, **variables):
        self.suite = suite
        self.paths = {path.casefold(): value for path, value in paths.items()}
        self.registry = registry or {}
        self.values = dict(variables)
        self.empty = empty
        self.tree = tree
        self.stack = []
        self.mutations = []
        self.reads = []
        self.errors = False
        self.silent = False
        self.confirm_exit = False
        self.prompts = 0

    def value(self, arg):
        if arg[:1] in ("'", '"') and arg[-1] == arg[0]:
            arg = arg[1:-1]
        return re.sub(r"\$[A-Za-z0-9_]+", lambda m: self.values.get(m[0], ""), arg)

    def call(self, name):
        if name in ("TSInspectSafeDirectory", "TSInspectPath", "un.TSInspectSafeDirectory"):
            path = self.values["$TSPath"]
            self.reads.append(path)
            state, key, canonical = self.paths.get(path.casefold(), ("0", path, path))
            self.values.update({"$TSPathState": state, "$TSPathKey": key, "$TSPath": canonical})
            return
        if name == "TSIsEmptyDirectory":
            self.values["$TSDirectoryEmpty"] = "1" if self.empty else "0"
            return
        if name in ("TSCheckDirectoryEntries", "un.TSVerifyOwnedTree"):
            self.values["$TSListOK"] = "1" if self.tree else "0"
            return
        if name == "TSContainsPath":
            name = "${P}TSContainsPath"
        self.run(self.suite.block(f"Function {name}"))

    def run(self, body):
        program = [line.strip() for line in body.splitlines() if line.strip()]
        labels = {line[:-1]: i for i, line in enumerate(program) if line.endswith(":")}
        pc = 0
        for _ in range(400):
            if pc == len(program):
                return
            line = program[pc]
            pc += 1
            if line.endswith(":"):
                continue
            op, *args = shlex.split(line, posix=False)
            value = self.value
            jump = "0"
            if op == "StrCpy":
                text = value(args[1])
                offset = int(value(args[3])) if len(args) == 4 else 0
                if len(args) > 2 and value(args[2]):
                    text = text[offset:offset + int(value(args[2]))]
                else:
                    text = text[offset:]
                self.values[args[0]] = text
            elif op == "StrCmp":
                equal = value(args[0]).casefold() == value(args[1]).casefold()
                jump = args[2] if equal else (args[3] if len(args) == 4 else "0")
            elif op == "StrLen":
                self.values[args[0]] = str(len(value(args[1])))
            elif op == "Goto":
                jump = args[0]
            elif op == "Call":
                self.call(args[0])
            elif op == "Push":
                self.stack.append(value(args[0]))
            elif op == "Pop":
                self.values[args[0]] = self.stack.pop()
            elif op == "ReadRegStr":
                self.values[args[0]] = self.registry.get(value(args[3]), "")
            elif op == "ClearErrors":
                self.errors = False
            elif op == "IfErrors":
                if self.errors:
                    jump = args[0]
            elif op in ("Delete", "RMDir"):
                self.mutations.append((op, value(args[0])))
            elif op == "Abort":
                raise ScriptAbort
            elif op == "SetErrorLevel":
                self.exit_code = int(value(args[0]))
            elif op == "IfSilent":
                if self.silent:
                    jump = args[0]
            elif op == "MessageBox":
                if "$(TSConfirmExit)" in line:
                    self.prompts += 1
                    if self.confirm_exit:
                        jump = args[args.index("IDOK") + 1]
            elif op == "Return":
                return
            else:
                raise AssertionError(f"unexpected hook instruction in simulation: {line}")
            if jump != "0":
                pc = labels[jump]
        raise AssertionError("hook branch did not terminate")


class InstallerGuardBehavior(HookSource):
    def test_native_confirm_cancel_silent_and_relaunch(self):
        directory = r"C:\Programs\TokenScope"
        exe = directory + r"\tokenscope.exe"
        for mode, states, expected, prompts in (
            ("ok", ["none"], None, 0),
            ("ok", ["error"], 2114, 0),
            ("cancel", ["found"], 1, 1),
            ("ok", ["found", "closed", "none"], None, 1),
            ("silent", ["found", "closed", "none"], None, 0),
            ("silent", ["found", "timeout"], 2113, 0),
            ("ok", ["found", "error"], 2114, 1),
            ("ok", ["found", "closed", "found"], 2112, 1),
            ("ok", ["found", "closed", "error"], 2114, 1),
        ):
            with self.subTest(mode=mode, states=states):
                m = GuardMachine(self, {exe: ("2", exe, exe)}, **{
                    "$INSTDIR": directory, "$TSNewPathKey": directory, "$TSCandidateKey": directory,
                })
                m.silent, m.confirm_exit = mode == "silent", mode == "ok"
                call, remaining, handles = m.call, list(states), []

                def probe(name):
                    if name == "TSInspectPath":
                        return call(name)
                    if name == "TSReleaseProcess":
                        handles.pop()
                        return
                    status = remaining.pop(0)
                    if name == "TSFindProcess":
                        self.assertFalse(handles)
                        self.assertEqual(m.values["$TSProcessPath"], exe)
                        if status == "found":
                            handles.append(exe)
                    else:
                        self.assertEqual(name, "TSRequestNativeExit")
                        self.assertEqual(handles, [exe])
                        self.assertEqual(m.prompts, prompts)
                    m.values["$TSProcessStatus"] = status

                m.call = probe
                guard = self.block("Function TSCloseNative")
                if expected is None:
                    m.run(guard)
                else:
                    with self.assertRaises(ScriptAbort):
                        m.run(guard)
                    self.assertEqual(m.exit_code, expected)
                self.assertEqual((remaining, handles, m.prompts), ([], [], prompts))
        for registered in ("", r"C:\Other"):
            m = GuardMachine(self, {}, **{"$TSNewPathKey": registered, "$TSCandidateKey": directory})
            m.run(guard)
            self.assertEqual(m.reads, [])

    def test_legacy_process_results_only_accept_clean_exit(self):
        # Only stub Win32 probes. Exercise the actual install guard, including
        # the second snapshot and ownership of every open process handle.
        for states, code in (
            (["none"], None), (["error"], 2108), (["found", "timeout"], 2106),
            (["found", "error"], 2108), (["found", "closed", "error"], 2108),
            (["found", "closed", "found"], 2107), (["found", "closed", "none"], None),
        ):
            with self.subTest(states=states):
                machine = GuardMachine(self, {}, **{"$TSLegacyState": "1"})
                remaining = list(states)
                handles = []

                def probe(name):
                    if name == "TSReleaseProcess":
                        handles.pop()
                        return
                    status = remaining.pop(0)
                    if name == "TSFindProcess":
                        self.assertIn(status, ("none", "found", "error"))
                        if status == "found":
                            handles.append("verified process")
                    else:
                        self.assertEqual(name, "TSRequestLegacyClose")
                        self.assertEqual(len(handles), 1)
                    machine.values["$TSProcessStatus"] = status

                machine.call = probe
                guard = self.block("Function TSCloseLegacy")
                if code is None:
                    machine.run(guard)
                else:
                    with self.assertRaises(ScriptAbort):
                        machine.run(guard)
                    self.assertEqual(machine.exit_code, code)
                self.assertEqual(remaining, [])
                self.assertEqual(handles, [])

    def test_final_target_matrix_uses_volume_key_and_never_reuses_old_path(self):
        root = r"\Device\HarddiskVolume4"
        old_key = root + r"\Legacy\TokenScope"
        own_key = root + r"\Programs\TokenScope"
        paths = {
            r"C:\Legacy\TokenScope": ("1", old_key, r"C:\Legacy\TokenScope"),
            r"X:\Legacy\TokenScope": ("0", old_key, r"X:\Legacy\TokenScope"),
            r"C:\Legacy": ("1", root + r"\Legacy", r"C:\Legacy"),
            r"C:\Legacy\TokenScope\another": ("0", old_key + r"\another", r"C:\Legacy\TokenScope\another"),
            r"C:\Other\TokenScope": ("1", root + r"\Other\TokenScope", r"C:\Other\TokenScope"),
            r"C:\Legacy\TokenScope-backup": ("0", old_key + "-backup", r"C:\Legacy\TokenScope-backup"),
            r"X:\Programs\TOKENS~1": ("1", own_key, r"X:\Programs\TokenScope"),
            r"C:\unsafe": ("-1", "", r"C:\unsafe"),
        }
        for path, empty, safe_tree, allowed in (
            (r"C:\Legacy\TokenScope", True, True, False),
            (r"X:\Legacy\TokenScope", True, True, False),
            (r"C:\Legacy", True, True, False),
            (r"C:\Legacy\TokenScope\another", True, True, False),
            (r"C:\Other\TokenScope", False, True, False),
            (r"C:\Other\TokenScope", True, True, True),
            (r"C:\Legacy\TokenScope-backup", True, True, True),
            (r"X:\Programs\TOKENS~1", False, True, True),
            (r"X:\Programs\TOKENS~1", False, False, False),
            (r"C:\unsafe", True, True, False),
        ):
            with self.subTest(path=path, empty=empty, safe_tree=safe_tree):
                machine = GuardMachine(
                    self, paths, empty=empty, tree=safe_tree,
                    **{"$INSTDIR": path, "$TSOldPathKey": old_key,
                       "$TSNewPathKey": own_key, "$TSNewDir": r"C:\Programs\TokenScope"},
                )
                machine.call("TSValidateInstallTarget")
                self.assertEqual(machine.values["$TSAllowed"], str(int(allowed)))
                self.assertEqual(machine.mutations, [])
                if path.endswith("TOKENS~1") and allowed:
                    self.assertEqual(machine.values["$TSCandidatePath"], r"C:\Programs\TokenScope")

    def test_legacy_junction_blocks_cleanup_even_with_program_witness(self):
        old = r"C:\legacy\TokenScope"
        exe = old + r"\tokenscope.exe"
        resources = old + r"\resources"
        for state in ("-1", "1"):
            with self.subTest(resources_state=state):
                machine = GuardMachine(
                    self,
                    {old: ("1", old, old), resources: (state, resources, resources),
                     exe: ("2", exe, exe)},
                    **{"$OldTauriDir": old},
                )
                if state == "-1":
                    with self.assertRaises(ScriptAbort):
                        machine.call("TSCleanupLegacy")
                    self.assertEqual(machine.mutations, [])
                    self.assertNotIn(exe, machine.reads)
                else:
                    machine.call("TSCleanupLegacy")
                    self.assertEqual(
                        machine.mutations,
                        [
                            ("Delete", exe),
                            ("Delete", old + r"\uninstall.exe"),
                            ("Delete", resources + r"\terms.md"),
                            ("RMDir", resources),
                            ("RMDir", old),
                        ],
                    )

    def test_uninstall_override_cannot_replace_the_registered_directory(self):
        own = r"C:\Programs\TokenScope"
        unrelated = r"C:\Users\Example\backup"
        for target, tree, ok in ((unrelated, True, False), (own, False, False), (own, True, True)):
            with self.subTest(target=target, tree=tree):
                machine = GuardMachine(
                    self, {own: ("1", own, own), unrelated: ("1", unrelated, unrelated)},
                    registry={"InstallLocation": own}, tree=tree, **{"$INSTDIR": target},
                )
                if ok:
                    machine.call("un.onInit")
                    self.assertEqual(machine.values["$INSTDIR"], own)
                else:
                    with self.assertRaises(ScriptAbort):
                        machine.call("un.onInit")
                self.assertEqual(machine.mutations, [])


if __name__ == "__main__":
    unittest.main()
