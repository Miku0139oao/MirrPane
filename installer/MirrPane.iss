; MirrPane per-user installer.
;
; Built by build-installer.ps1, which passes:
;   /DAppVersion=<version> /DSourceDir=<packaged folder>
;   /DOutputBaseFilename=<name> [more /D defines]
; The installer needs no administrator rights: it installs under the user's
; LocalAppData, where the receiver may write its config, logs and screenshots
; beside the executable as the portable build does.
;
; The identity defines (AppId, AppName, DefaultDirName, RunValueName,
; VcamClsid) exist so scripts/test-installer.ps1 can compile an isolated test
; installer from this same script without touching a real MirrPane install;
; production builds use the defaults below.

#ifndef AppVersion
  #define AppVersion "0.0.0"
#endif
#ifndef SourceDir
  #define SourceDir "..\dist\鏡屏-0.0.0"
#endif
#ifndef OutputBaseFilename
  #define OutputBaseFilename "MirrPane-" + AppVersion + "-setup"
#endif
#ifndef AppId
  #define AppId "{{9F1B0C86-3C7A-4D2E-9A61-5B0F5D2C7E31}"
#endif
#ifndef AppName
  #define AppName "鏡屏 MirrPane"
#endif
#ifndef AppExe
  #define AppExe "MirrPane.exe"
#endif
#ifndef DefaultDirName
  #define DefaultDirName "{localappdata}\Programs\MirrPane"
#endif
#ifndef RunValueName
  #define RunValueName "MirrPane"
#endif
; The virtual camera COM class IDs without braces (braces are added where
; needed so the same defines work for Inno constants and [Code] strings).
#ifndef VcamClsid
  #define VcamClsid "7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57"
#endif
#ifndef VcamInstanceClsid
  #define VcamInstanceClsid "860BB310-5D01-11d0-BD3B-00A0C911CE86"
#endif
; Event older MirrPane builds (before the path-scoped event) listen to. The
; isolated test harness overrides it with a unique name so a test can never
; signal a real running MirrPane in the same logon session.
#ifndef LegacyUpdateQuitEvent
  #define LegacyUpdateQuitEvent "Local\MirrPane.UpdateQuit"
#endif
; Inno Setup registry paths need the literal brace doubled ({{) because Inno
; expands {constants}. ISPP passes "{{" through unchanged, so these defines add
; the doubled brace and the closing "}" around the raw GUID.
#define VcamClsidInno "{{" + VcamClsid + "}"
#define VcamInstanceClsidInno "{{" + VcamInstanceClsid + "}"

[Setup]
AppId={#AppId}
AppName={#AppName}
AppVersion={#AppVersion}
AppVerName={#AppName} {#AppVersion}
AppPublisher=MirrPane
AppPublisherURL=https://github.com/Miku0139oao/MirrPane
AppSupportURL=https://github.com/Miku0139oao/MirrPane/issues
AppUpdatesURL=https://github.com/Miku0139oao/MirrPane/releases
DefaultDirName={#DefaultDirName}
DefaultGroupName={#AppName}
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
OutputBaseFilename={#OutputBaseFilename}
SetupIconFile=..\assets\mirrpane.ico
UninstallDisplayIcon={app}\{#AppExe}
LicenseFile=..\LICENSE
Compression=lzma2/max
SolidCompression=yes
WizardStyle=modern
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0
; Running-instance handling is done path-scoped in [Code]: only processes
; whose executable is {app}\MirrPane.exe are signalled or closed, so a
; portable or demo MirrPane running from another folder is never touched.
; Restart Manager is disabled for the same reason. A loaded virtual camera DLL
; is moved aside in [Code] before Setup writes the new one.
CloseApplications=no
RestartApplications=no

[Languages]
; Traditional Chinese first so it is the default when Windows' UI language is
; not one of the listed languages; English users get the English messages.
; Languages\ChineseTraditional.isl is the unofficial translation vendored
; from jrsoftware/issrc (Files\Languages\ChineseTraditional.isl, tag is-7_1_1;
; Inno Setup 6.5.0+ messages) so CI does not download third-party files.
Name: "chinesetraditional"; MessagesFile: "Languages\ChineseTraditional.isl"
Name: "english"; MessagesFile: "compiler:Default.isl"

[CustomMessages]
english.CloseFailed=Setup could not close the running MirrPane (it may be busy finishing a recording). Close it and run Setup again.
chinesetraditional.CloseFailed=安裝程式無法關閉執行中的鏡屏（可能正在完成錄影）。請先關閉鏡屏，再重新執行安裝程式。
english.VcamRenameFailed=Setup cannot update the virtual camera component because %1 cannot be moved aside. Close the application using it and run Setup again.
chinesetraditional.VcamRenameFailed=安裝程式無法更新虛擬攝影機元件，因為無法將 %1 移開。請關閉正在使用它的應用程式，再重新執行安裝程式。
english.UninstallKeepPrompt=Keep your MirrPane settings, logs and screenshots? Choose Yes to keep them (recommended) or No to delete them. Recordings are always kept. Folder: %1
chinesetraditional.UninstallKeepPrompt=要保留鏡屏的設定、日誌與截圖嗎？按「是」保留（建議），按「否」刪除它們。錄影檔一律保留。資料夾：%1

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"; Flags: unchecked

[Files]
Source: "{#SourceDir}\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{autoprograms}\{#AppName}"; Filename: "{app}\{#AppExe}"
Name: "{autodesktop}\{#AppName}"; Filename: "{app}\{#AppExe}"; Tasks: desktopicon

[Run]
Filename: "{app}\{#AppExe}"; Description: "{cm:LaunchProgram,{#AppName}}"; Flags: nowait postinstall skipifsilent

[Registry]
; Launch at sign-in writes this value while the app runs; uninstalling removes
; it if present without creating or overwriting it at install time. ValueType
; none is required: with string, Setup would write an empty value over the
; running app's startup command because the Run key itself already exists.
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: none; ValueName: "{#RunValueName}"; Flags: uninsdeletevalue dontcreatekey
; DirectShow virtual camera registration written by the app's install button
; (HKCU\Software\Classes\CLSID\{7C4E2B1A-...}). dontcreatekey keeps install
; from registering the camera; uninstalling removes whatever is there. The
; shared Instance parent is left alone because other cameras live under it.
; A machine-wide (HKLM) registration is removed best-effort in [Code] through
; the app's elevated --mirrpane-vircam-remove helper.
Root: HKCU; Subkey: "Software\Classes\CLSID\{#VcamClsidInno}"; Flags: uninsdeletekey dontcreatekey
Root: HKCU; Subkey: "Software\Classes\CLSID\{#VcamInstanceClsidInno}\Instance\{#VcamClsidInno}"; Flags: uninsdeletekey dontcreatekey

[UninstallDelete]
; Release-managed downloads are always removed. User data (config, logs,
; screenshots, unknown files and recordings) is NOT listed here: the [Code]
; section asks whether to delete config/logs/screenshots (default: keep; silent
; uninstall keeps them; /DELETEUSERDATA deletes them) and never deletes
; recordings.
Type: filesandordirs; Name: "{app}\ffmpeg"
; Android platform-tools installed by the app's one-click adb download.
Type: filesandordirs; Name: "{app}\platform-tools"
; Virtual camera DLL images moved aside by an update or uninstall while another
; program had the filter loaded.
Type: files; Name: "{app}\virtual-camera\MirrPaneVirtualCamera.dll.old-*"
; Pre-merge layout: the receiver and its runtime lived under backend\.
Type: filesandordirs; Name: "{app}\backend\ffmpeg"
Type: files; Name: "{app}\backend\airplayd.exe"
Type: files; Name: "{app}\backend\*.dll"

[Code]
const
  EVENT_MODIFY_STATE = $0002;
  PROCESS_QUERY_LIMITED_INFORMATION = $1000;
  PROCESS_TERMINATE = $0001;
  SYNCHRONIZE = $00100000;
  TH32CS_SNAPPROCESS = 2;
  WAIT_OBJECT_0 = 0;
  ERROR_NO_MORE_FILES = 18;
  MAX_TARGET_PROCESSES = 32;
  LEGACY_UPDATE_QUIT_EVENT = '{#LegacyUpdateQuitEvent}';
  ASCII_UPPER = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ';
  ASCII_LOWER = 'abcdefghijklmnopqrstuvwxyz';
  HEX_DIGITS = '0123456789abcdef';

type
  TProcessEntry32W = record
    dwSize: DWORD;
    cntUsage: DWORD;
    th32ProcessID: DWORD;
    th32DefaultHeapID: UINT_PTR;
    th32ModuleID: DWORD;
    cntThreads: DWORD;
    th32ParentProcessID: DWORD;
    pcPriClassBase: LongInt;
    dwFlags: DWORD;
    szExeFile: array[0..259] of WideChar;
  end;

  TTargetProcess = record
    Id: DWORD;
    Handle: THandle;
  end;

  TTargetProcesses = array[0..MAX_TARGET_PROCESSES - 1] of TTargetProcess;

function OpenEventW(dwDesiredAccess: DWORD; bInheritHandle: BOOL; lpName: String): THandle;
  external 'OpenEventW@kernel32.dll stdcall';
function SetEvent(hEvent: THandle): BOOL;
  external 'SetEvent@kernel32.dll stdcall';
function CloseHandle(hObject: THandle): BOOL;
  external 'CloseHandle@kernel32.dll stdcall';
function GetCurrentProcessId(): DWORD;
  external 'GetCurrentProcessId@kernel32.dll stdcall';
function ProcessIdToSessionId(dwProcessId: DWORD; var pSessionId: DWORD): BOOL;
  external 'ProcessIdToSessionId@kernel32.dll stdcall';
function CreateToolhelp32Snapshot(dwFlags, th32ProcessID: DWORD): THandle;
  external 'CreateToolhelp32Snapshot@kernel32.dll stdcall';
function Process32FirstW(hSnapshot: THandle; var lppe: TProcessEntry32W): BOOL;
  external 'Process32FirstW@kernel32.dll stdcall';
function Process32NextW(hSnapshot: THandle; var lppe: TProcessEntry32W): BOOL;
  external 'Process32NextW@kernel32.dll stdcall';
function OpenProcess(dwDesiredAccess: DWORD; bInheritHandle: BOOL; dwProcessId: DWORD): THandle;
  external 'OpenProcess@kernel32.dll stdcall';
function QueryFullProcessImageNameW(hProcess: THandle; dwFlags: DWORD; lpExeName: String; var lpdwSize: DWORD): BOOL;
  external 'QueryFullProcessImageNameW@kernel32.dll stdcall';
function WaitForSingleObject(hHandle: THandle; dwMilliseconds: DWORD): DWORD;
  external 'WaitForSingleObject@kernel32.dll stdcall';
function TerminateProcess(hProcess: THandle; uExitCode: DWORD): BOOL;
  external 'TerminateProcess@kernel32.dll stdcall';

var
  VcamDllPath: String;
  VcamOldImage: String;
  InstallFilesDone: Boolean;
  DeleteUserDataOnUninstall: Boolean;

function TaskKill(const Params: String): Integer;
var
  Code: Integer;
begin
  Result := -1;
  if Exec(ExpandConstant('{sys}\taskkill.exe'), Params, '', SW_HIDE, ewWaitUntilTerminated, Code) then
    Result := Code;
end;

function NormalizeInstallDir(const Dir: String): String;
var
  I: Integer;
  C: String;
begin
  Result := '';
  for I := 1 to Length(Dir) do begin
    C := Copy(Dir, I, 1);
    if C = '/' then
      C := '\';
    Result := Result + C;
  end;
  while (Length(Result) > 3) and (Copy(Result, Length(Result), 1) = '\') do
    Result := Copy(Result, 1, Length(Result) - 1);
end;

function AppendPath(const Dir, Leaf: String): String;
var
  D: String;
begin
  D := NormalizeInstallDir(Dir);
  if Copy(D, Length(D), 1) = '\' then
    Result := D + Leaf
  else
    Result := D + '\' + Leaf;
end;

function AsciiLower(const S: String): String;
var
  I, P: Integer;
  C: String;
begin
  Result := '';
  for I := 1 to Length(S) do begin
    C := Copy(S, I, 1);
    P := Pos(C, ASCII_UPPER);
    if P > 0 then
      Result := Result + Copy(ASCII_LOWER, P, 1)
    else
      Result := Result + C;
  end;
end;

function Hex8(Value: Int64): String;
var
  I: Integer;
  V: Int64;
begin
  V := Value and 4294967295;
  Result := '';
  for I := 1 to 8 do begin
    Result := Copy(HEX_DIGITS, Int64(V and 15) + 1, 1) + Result;
    V := V shr 4;
  end;
end;

{ Path-scoped update event shared with the Go app (backend/cmd/mirrpane/
  updatequit_windows.go). Algorithm:
    1. Normalize the absolute install directory: '/' -> '\', strip trailing
       '\' while longer than 3 characters (drive root).
    2. Lowercase ASCII letters A-Z only (other characters unchanged).
    3. Encode as UTF-16LE code units (low byte, then high byte; surrogate pairs
       are two code units).
    4. FNV-1a 32-bit: h = 2166136261; for each byte: h = (h xor byte) *
       16777619 (mod 2^32).
    5. Format h as 8 lowercase hex digits after 'Local\MirrPane.UpdateQuit-'.
  The Go side must apply the same normalization and ASCII-only lowercasing. }
function UpdateQuitEventName(const InstallDir: String): String;
var
  S: String;
  I, Code: Integer;
  H: Int64;
begin
  S := AsciiLower(NormalizeInstallDir(InstallDir));
  H := 2166136261;
  for I := 1 to Length(S) do begin
    Code := Ord(S[I]);
    H := ((H xor (Code and 255)) * 16777619) and 4294967295;
    H := ((H xor ((Code shr 8) and 255)) * 16777619) and 4294967295;
  end;
  Result := 'Local\MirrPane.UpdateQuit-' + Hex8(H);
end;

function SignalEventNamed(const Name: String): Boolean;
var
  H: THandle;
begin
  Result := False;
  H := OpenEventW(EVENT_MODIFY_STATE, False, Name);
  if H = 0 then
    Exit;
  try
    Result := SetEvent(H);
  finally
    CloseHandle(H);
  end;
end;

function CloseToTrayEnabled(const AppDir: String): Boolean;
var
  Prefs, Slice: AnsiString;
  P: Integer;
begin
  Result := False;
  if not LoadStringFromFile(AppendPath(AppendPath(AppDir, 'config'), 'ui_prefs.json'), Prefs) then
    Exit;
  P := Pos('"closeToTray"', Prefs);
  if P > 0 then begin
    Slice := Copy(Prefs, P, 40);
    Result := Pos(': true', Slice) > 0;
  end;
end;

function ProcessExecutable(Process: THandle; var Path: String): Boolean;
var
  Size: DWORD;
begin
  Size := 32768;
  SetLength(Path, Size);
  Result := QueryFullProcessImageNameW(Process, 0, Path, Size);
  if Result then
    SetLength(Path, Size)
  else
    Path := '';
end;

function PathsEqual(const A, B: String): Boolean;
var
  NA, NB: String;
  I: Integer;
  C: String;
begin
  NA := '';
  for I := 1 to Length(A) do begin
    C := Copy(A, I, 1);
    if C = '/' then C := '\';
    NA := NA + C;
  end;
  NB := '';
  for I := 1 to Length(B) do begin
    C := Copy(B, I, 1);
    if C = '/' then C := '\';
    NB := NB + C;
  end;
  while (Length(NA) > 3) and (Copy(NA, Length(NA), 1) = '\') do
    NA := Copy(NA, 1, Length(NA) - 1);
  while (Length(NB) > 3) and (Copy(NB, Length(NB), 1) = '\') do
    NB := Copy(NB, 1, Length(NB) - 1);
  Result := CompareText(NA, NB) = 0;
end;

{ Collects this session's processes whose full image path equals TargetExe.
  Handles are opened with SYNCHRONIZE so the caller can wait on process exit
  without PID-reuse races. Returns the count, or -1 when the process list
  could not be read. }
function CollectTargetProcesses(const TargetExe: String; var Procs: TTargetProcesses): Integer;
var
  Snapshot, Process: THandle;
  Entry: TProcessEntry32W;
  Name, Path: String;
  I, Count: Integer;
  Session, SetupSession: DWORD;
  HasSetupSession: Boolean;
begin
  Result := -1;
  Count := 0;
  HasSetupSession := ProcessIdToSessionId(GetCurrentProcessId(), SetupSession);
  Snapshot := CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0);
  if (Snapshot = 0) or (Snapshot = THandle(-1)) then
    Exit;
  try
    Entry.dwSize := SizeOf(Entry);
    if not Process32FirstW(Snapshot, Entry) then
      Exit;
    repeat
      if (Entry.th32ProcessID <> 0) and (Entry.th32ProcessID <> GetCurrentProcessId()) then begin
        Name := '';
        for I := 0 to 259 do begin
          if Entry.szExeFile[I] = #0 then
            Break;
          Name := Name + Entry.szExeFile[I];
        end;
        if CompareText(Name, '{#AppExe}') = 0 then begin
          if not ProcessIdToSessionId(Entry.th32ProcessID, Session) then
            Session := 0;
          if (not HasSetupSession) or (Session = SetupSession) then begin
            Process := OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION or SYNCHRONIZE or PROCESS_TERMINATE,
              False, Entry.th32ProcessID);
            if Process <> 0 then begin
              if WaitForSingleObject(Process, 0) = WAIT_OBJECT_0 then begin
                CloseHandle(Process);
              end else begin
                if ProcessExecutable(Process, Path) and PathsEqual(Path, TargetExe) then begin
                  if Count < MAX_TARGET_PROCESSES then begin
                    Procs[Count].Id := Entry.th32ProcessID;
                    Procs[Count].Handle := Process;
                    Inc(Count);
                  end else begin
                    Log('More than ' + IntToStr(MAX_TARGET_PROCESSES) + ' processes at ' + TargetExe + '; ignoring the rest.');
                    CloseHandle(Process);
                  end;
                end else begin
                  CloseHandle(Process);
                end;
              end;
            end;
          end;
        end;
      end;
    until not Process32NextW(Snapshot, Entry);
    if DLLGetLastError() <> ERROR_NO_MORE_FILES then begin
      { Release handles opened before the enumeration failed. }
      for I := 0 to Count - 1 do
        CloseHandle(Procs[I].Handle);
      Exit;
    end;
    Result := Count;
  finally
    CloseHandle(Snapshot);
  end;
end;

function RemainingTargets(const Procs: TTargetProcesses; Count: Integer): Integer;
var
  I: Integer;
begin
  Result := 0;
  for I := 0 to Count - 1 do begin
    if Procs[I].Id <> 0 then begin
      if WaitForSingleObject(Procs[I].Handle, 0) <> WAIT_OBJECT_0 then
        Inc(Result);
    end;
  end;
end;

{ Stops MirrPane processes running from this exact installation directory.
  Only same-session processes whose full image path equals the install folder's
  MirrPane.exe are considered, so a portable or demo MirrPane running from another folder is
  never asked to exit or killed.

  Current builds listen to the path-scoped update event and exit through their
  normal shutdown path (settings flushed, recording finalized). Builds from
  before that event only listen to the legacy Local\MirrPane.UpdateQuit event;
  it is signalled only after a process of this installation has been found.
  Remaining processes get a polite window close (taskkill /PID without /F, which
  works for old builds without any event), then a forced stop. }
function CloseRunningMirrPane(const AppDir: String): Boolean;
var
  TargetExe, ScopedEvent: String;
  Procs: TTargetProcesses;
  Count, I, Waits, Code: Integer;
  ScopedSignaled: Boolean;
begin
  Result := False;
  TargetExe := AppendPath(AppDir, '{#AppExe}');
  ScopedEvent := UpdateQuitEventName(AppDir);
  { Safe even when nothing is running: the event only exists when a MirrPane
    installed in this exact folder is running. }
  ScopedSignaled := SignalEventNamed(ScopedEvent);
  if ScopedSignaled then
    Log('Signalled path-scoped update event ' + ScopedEvent + '.');
  Count := CollectTargetProcesses(TargetExe, Procs);
  if Count < 0 then begin
    Log('Could not enumerate running processes to check for MirrPane at ' + TargetExe + '.');
    Exit;
  end;
  if Count = 0 then begin
    Result := True;
    Exit;
  end;
  Log('Found ' + IntToStr(Count) + ' running process(es) at ' + TargetExe + '.');
  if not ScopedSignaled then begin
    if SignalEventNamed(LEGACY_UPDATE_QUIT_EVENT) then
      Log('Signalled legacy update event for an older MirrPane build.');
  end;
  { Give a signalled build up to 15 seconds to flush settings and finalize a
    recording. }
  for Waits := 1 to 150 do begin
    if RemainingTargets(Procs, Count) = 0 then
      Break;
    Sleep(100);
  end;
  if RemainingTargets(Procs, Count) > 0 then begin
    for I := 0 to Count - 1 do begin
      if (Procs[I].Id <> 0) and (WaitForSingleObject(Procs[I].Handle, 0) <> WAIT_OBJECT_0) then begin
        Code := TaskKill('/PID ' + IntToStr(Procs[I].Id));
        Log('Asked process ' + IntToStr(Procs[I].Id) + ' to close its window (taskkill result ' + IntToStr(Code) + ').');
      end;
    end;
    if CloseToTrayEnabled(AppDir) then
      Waits := 10   { 1 second: a close-to-tray build hides its window instead of exiting }
    else
      Waits := 120; { 12 seconds: covers recording stop and an MP4 conversion }
    for I := 1 to Waits do begin
      if RemainingTargets(Procs, Count) = 0 then
        Break;
      Sleep(100);
    end;
  end;
  if RemainingTargets(Procs, Count) > 0 then begin
    Log('MirrPane did not exit gracefully; terminating the remaining process(es).');
    for I := 0 to Count - 1 do begin
      if (Procs[I].Id <> 0) and (WaitForSingleObject(Procs[I].Handle, 0) <> WAIT_OBJECT_0) then begin
        Code := TaskKill('/F /PID ' + IntToStr(Procs[I].Id));
        Log('taskkill /F /PID ' + IntToStr(Procs[I].Id) + ' result ' + IntToStr(Code) + '.');
        if WaitForSingleObject(Procs[I].Handle, 2000) <> WAIT_OBJECT_0 then
          TerminateProcess(Procs[I].Handle, 1);
      end;
    end;
    for Waits := 1 to 30 do begin
      if RemainingTargets(Procs, Count) = 0 then
        Break;
      Sleep(100);
    end;
  end;
  Result := True;
  for I := 0 to Count - 1 do begin
    if WaitForSingleObject(Procs[I].Handle, 0) <> WAIT_OBJECT_0 then begin
      Result := False;
      Log('MirrPane process ' + IntToStr(Procs[I].Id) + ' is still running.');
    end;
    CloseHandle(Procs[I].Handle);
  end;
end;

function VcamClsidKey(): String;
begin
  Result := 'Software\Classes\CLSID\' + '{' + '{#VcamClsid}' + '}';
end;

function VcamInstanceKey(): String;
begin
  Result := 'Software\Classes\CLSID\' + '{' + '{#VcamInstanceClsid}' + '}' +
    '\Instance\' + '{' + '{#VcamClsid}' + '}';
end;

#ifdef TestInstaller
{ Isolated smoke-test build (scripts/test-installer.ps1): never probe or
  prompt for the machine-wide registration, so a test uninstall cannot show a
  UAC prompt for, or remove, a real installation's HKLM camera entry. }
function MachineVircamRegistered(): Boolean;
begin
  Result := False;
end;
#else
function MachineVircamRegistered(): Boolean;
begin
  Result := RegKeyExists(HKLM, VcamClsidKey()) or RegKeyExists(HKLM, VcamInstanceKey());
end;
#endif

{ Removes the machine-wide (HKLM) virtual camera registration through the
  app's elevated hidden helper. Best effort: an absent executable, a declined
  UAC prompt or a failed run is logged and the uninstall continues. }
procedure RemoveMachineVirtualCamera();
var
  ExePath: String;
  ErrorCode: Integer;
begin
  ExePath := ExpandConstant('{app}\{#AppExe}');
  if not FileExists(ExePath) then begin
    Log('Machine-wide virtual camera registration exists but ' + ExePath +
      ' is missing; skipping elevated removal.');
    Exit;
  end;
  if ShellExec('runas', ExePath, '--mirrpane-vircam-remove', ExpandConstant('{app}'),
      SW_HIDE, ewWaitUntilTerminated, ErrorCode) then
    Log('Ran the elevated virtual camera removal helper (exit code ' + IntToStr(ErrorCode) + ').')
  else
    Log('Could not run the elevated virtual camera removal helper (error ' + IntToStr(ErrorCode) +
      '); the HKLM registration may remain.');
end;

{ The DirectShow filter DLL is registered inside the install folder and stays
  mapped in every application that opened the camera (Discord, browsers, OBS).
  Such a process cannot be asked to release it while it runs: the file cannot
  be overwritten or deleted, but it can be renamed in place. Move the loaded
  image aside so Setup can write the new DLL at the registered path; the
  running applications keep the old code until they restart, and the app
  removes the stale image on a later launch. }
function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Dir, OldName: String;
  Counter: Integer;
begin
  Result := '';
  NeedsRestart := False;
  if not CloseRunningMirrPane(ExpandConstant('{app}')) then begin
    Result := CustomMessage('CloseFailed');
    Exit;
  end;
  VcamDllPath := ExpandConstant('{app}\virtual-camera\MirrPaneVirtualCamera.dll');
  if not FileExists(VcamDllPath) then
    Exit;
  Dir := ExtractFileDir(VcamDllPath);
  Counter := 1;
  repeat
    if Counter = 1 then
      OldName := Dir + '\MirrPaneVirtualCamera.dll.old-{#AppVersion}'
    else
      OldName := Dir + '\MirrPaneVirtualCamera.dll.old-{#AppVersion}.' + IntToStr(Counter);
    Inc(Counter);
  until not FileExists(OldName);
  if not RenameFile(VcamDllPath, OldName) then begin
    Result := FmtMessage(CustomMessage('VcamRenameFailed'), [VcamDllPath]);
    Exit;
  end;
  VcamOldImage := OldName;
  Log('Moved the previous virtual camera DLL aside to ' + OldName);
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then begin
    InstallFilesDone := True;
    { The new DLL is in place. Remove the previous image if no process still
      has it loaded; a locked image stays until the app's next launch. }
    if (VcamOldImage <> '') and FileExists(VcamOldImage) then
      if DeleteFile(VcamOldImage) then
        VcamOldImage := ''
      else
        Log('Virtual camera DLL is loaded by another process; kept the previous image at ' + VcamOldImage);
  end;
end;

procedure DeinitializeSetup();
begin
  { Cancelled or aborted before the new files were in place: put the previous
    image back so the registered camera keeps working. A partial new copy is
    removed first; after ssPostInstall the installation is complete and the
    previous image must not replace the new DLL. }
  if (VcamOldImage = '') or (not FileExists(VcamOldImage)) or InstallFilesDone then
    Exit;
  if FileExists(VcamDllPath) then
    if not DeleteFile(VcamDllPath) then
      Exit;
  if RenameFile(VcamOldImage, VcamDllPath) then
    Log('Restored the previous virtual camera DLL: ' + VcamDllPath);
end;

{ ---- Uninstall ----------------------------------------------------------------- }

function HasCommandLineToken(const Token: String): Boolean;
var
  Tail, Current: String;
  I: Integer;
begin
  Result := False;
  Tail := GetCmdTail();
  Current := '';
  for I := 1 to Length(Tail) + 1 do begin
    if (I > Length(Tail)) or (Tail[I] = ' ') or (Tail[I] = #9) then begin
      if Current <> '' then begin
        if CompareText(Current, Token) = 0 then begin
          Result := True;
          Exit;
        end;
        Current := '';
      end;
    end else if Tail[I] <> '"' then
      Current := Current + Tail[I];
  end;
end;

function HasUserDataToDelete(): Boolean;
var
  Dir: String;
begin
  Dir := ExpandConstant('{app}');
  Result := DirExists(AppendPath(Dir, 'config')) or DirExists(AppendPath(Dir, 'logs')) or
    DirExists(AppendPath(Dir, 'screenshots'));
end;

{ Default is to keep settings, logs and screenshots: silent uninstalls and
  /SUPPRESSMSGBOXES keep them, /DELETEUSERDATA deletes them without asking, and
  interactive uninstalls ask with Keep preselected. Recordings are never
  deleted by the uninstaller. }
function DecideDeleteUserData(): Boolean;
var
  Answer: Integer;
begin
  Result := False;
  if HasCommandLineToken('/DELETEUSERDATA') then begin
    Result := True;
    Log('Uninstall flag /DELETEUSERDATA: settings, logs and screenshots will be deleted.');
    Exit;
  end;
  if UninstallSilent() then begin
    Log('Silent uninstall: keeping settings, logs, screenshots and recordings.');
    Exit;
  end;
  if not HasUserDataToDelete() then begin
    Log('No settings, logs or screenshots found to remove.');
    Exit;
  end;
  Answer := SuppressibleMsgBox(
    FmtMessage(CustomMessage('UninstallKeepPrompt'), [ExpandConstant('{app}')]),
    mbConfirmation, MB_YESNO, IDYES);
  Result := Answer = IDNO;
  if Result then
    Log('Uninstall: user chose to delete settings, logs and screenshots.')
  else
    Log('Uninstall: user chose to keep settings, logs and screenshots.');
end;

procedure DeleteUserDataDirs();
var
  Dir, Target: String;
begin
  Dir := ExpandConstant('{app}');
  Target := AppendPath(Dir, 'config');
  if DirExists(Target) and not DelTree(Target, True, True, True) then
    Log('Could not remove ' + Target);
  Target := AppendPath(Dir, 'logs');
  if DirExists(Target) and not DelTree(Target, True, True, True) then
    Log('Could not remove ' + Target);
  Target := AppendPath(Dir, 'screenshots');
  if DirExists(Target) and not DelTree(Target, True, True, True) then
    Log('Could not remove ' + Target);
end;

{ A streaming app may still have the virtual camera filter loaded. The live
  DLL cannot be deleted then (and the uninstaller's own deletion of the file
  would fail), but it can be renamed in place. Move it aside so the original
  path is free; the locked image is left to the [UninstallDelete] .old-* rule
  and disappears once the apps using it exit. }
procedure ReleaseVirtualCameraDllForUninstall();
var
  Live, Dir, Aside: String;
  Counter: Integer;
begin
  Live := ExpandConstant('{app}\virtual-camera\MirrPaneVirtualCamera.dll');
  if not FileExists(Live) then
    Exit;
  if DeleteFile(Live) then begin
    Log('Deleted the virtual camera DLL before uninstall.');
    Exit;
  end;
  Dir := ExtractFileDir(Live);
  Counter := 1;
  repeat
    if Counter = 1 then
      Aside := Dir + '\MirrPaneVirtualCamera.dll.old-uninstall-{#AppVersion}'
    else
      Aside := Dir + '\MirrPaneVirtualCamera.dll.old-uninstall-{#AppVersion}.' + IntToStr(Counter);
    Inc(Counter);
  until not FileExists(Aside);
  if RenameFile(Live, Aside) then
    Log('Moved the loaded virtual camera DLL aside to ' + Aside)
  else
    Log('The virtual camera DLL is in use and could not be moved aside: ' + Live);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  AppDir: String;
begin
  if CurUninstallStep = usUninstall then begin
    AppDir := ExpandConstant('{app}');
    DeleteUserDataOnUninstall := DecideDeleteUserData();
    { Close only this installation's MirrPane processes (path-scoped). }
    if not CloseRunningMirrPane(AppDir) then
      Log('Some MirrPane processes at ' + AppDir + ' could not be closed; continuing the uninstall.');
    { Machine-wide virtual camera registration needs the app's elevated
      helper; run it while the executable still exists. Best effort. }
    if MachineVircamRegistered() then
      RemoveMachineVirtualCamera();
    ReleaseVirtualCameraDllForUninstall();
    if DeleteUserDataOnUninstall then
      DeleteUserDataDirs();
  end;
end;
