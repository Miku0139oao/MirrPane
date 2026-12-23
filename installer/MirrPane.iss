; MirrPane per-user installer.
;
; Built by build-installer.ps1, which passes:
;   /DAppVersion=<version> /DSourceDir=<packaged folder>
; The installer needs no administrator rights: it installs under the user's
; LocalAppData, where the receiver may write its config, logs and screenshots
; beside the executable as the portable build does.

#ifndef AppVersion
  #define AppVersion "0.0.0"
#endif
#ifndef SourceDir
  #define SourceDir "..\dist\鏡屏-0.0.0"
#endif
#define AppName "鏡屏 MirrPane"
#define AppExe "MirrPane.exe"

[Setup]
AppId={{9F1B0C86-3C7A-4D2E-9A61-5B0F5D2C7E31}
AppName={#AppName}
AppVersion={#AppVersion}
AppVerName={#AppName} {#AppVersion}
AppPublisher=MirrPane
AppPublisherURL=https://github.com/Miku0139oao/MirrPane
AppSupportURL=https://github.com/Miku0139oao/MirrPane/issues
AppUpdatesURL=https://github.com/Miku0139oao/MirrPane/releases
DefaultDirName={localappdata}\Programs\MirrPane
DefaultGroupName={#AppName}
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
OutputBaseFilename=MirrPane-{#AppVersion}-setup
SetupIconFile=..\assets\mirrpane.ico
UninstallDisplayIcon={app}\{#AppExe}
LicenseFile=..\LICENSE
Compression=lzma2/max
SolidCompression=yes
WizardStyle=modern
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0
; Close the running MirrPane itself (UI and receiver processes) and force it
; when a close-to-tray handler ignores the polite request. Only MirrPane.exe
; is checked: browsers, Discord and OBS that loaded the virtual camera DLL are
; not closed, because [Code] moves a loaded DLL aside before Setup writes the
; new one (see PrepareToInstall below).
CloseApplications=force
CloseApplicationsFilter=MirrPane.exe
RestartApplications=no

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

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
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: none; ValueName: "MirrPane"; Flags: uninsdeletevalue dontcreatekey
; DirectShow virtual camera registration written by the app's install button
; (HKCU\Software\Classes\CLSID\{7C4E2B1A-...}). dontcreatekey keeps install
; from registering the camera; uninstalling removes whatever is there. The
; shared Instance parent is left alone because other cameras live under it.
Root: HKCU; Subkey: "Software\Classes\CLSID\{{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}"; Flags: uninsdeletekey dontcreatekey
Root: HKCU; Subkey: "Software\Classes\CLSID\{{860BB310-5D01-11d0-BD3B-00A0C911CE86}\Instance\{{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}"; Flags: uninsdeletekey dontcreatekey

[UninstallDelete]
Type: filesandordirs; Name: "{app}\config"
Type: filesandordirs; Name: "{app}\logs"
Type: filesandordirs; Name: "{app}\screenshots"
Type: filesandordirs; Name: "{app}\ffmpeg"
; Android platform-tools installed by the app's one-click adb download.
Type: filesandordirs; Name: "{app}\platform-tools"
; Virtual camera DLL images moved aside by an update while another program
; had the filter loaded.
Type: files; Name: "{app}\virtual-camera\MirrPaneVirtualCamera.dll.old-*"
; Pre-merge layout: the receiver and its runtime lived under backend\.
Type: filesandordirs; Name: "{app}\backend\ffmpeg"
Type: files; Name: "{app}\backend\airplayd.exe"
Type: files; Name: "{app}\backend\*.dll"

[Code]
function OpenEventW(dwDesiredAccess, bInheritHandle: DWORD; lpName: String): THandle;
  external 'OpenEventW@kernel32.dll stdcall';
function SetEvent(hEvent: THandle): DWORD;
  external 'SetEvent@kernel32.dll stdcall';
function CloseHandle(hObject: THandle): DWORD;
  external 'CloseHandle@kernel32.dll stdcall';

var
  VcamDllPath: String;
  VcamOldImage: String;
  InstallFilesDone: Boolean;

function TaskKill(const Params: String): Integer;
var
  Code: Integer;
begin
  Result := -1;
  if Exec(ExpandConstant('{sys}\taskkill.exe'), Params, '', SW_HIDE, ewWaitUntilTerminated, Code) then
    Result := Code;
end;

function CloseToTrayEnabled(): Boolean;
var
  Prefs, Slice: AnsiString;
  P: Integer;
begin
  Result := False;
  if not LoadStringFromFile(ExpandConstant('{app}\config\ui_prefs.json'), Prefs) then
    Exit;
  P := Pos('"closeToTray"', Prefs);
  if P > 0 then begin
    Slice := Copy(Prefs, P, 40);
    Result := Pos(': true', Slice) > 0;
  end;
end;

{ Tells a running build that the installer needs it to exit. Newer builds
  create this per-session event and quit through the same path as the tray's
  結束 (settings flushed, recording finalized, receiver stopped), regardless of
  the close-to-tray preference. EVENT_MODIFY_STATE = $0002. }
function SignalUpdateQuit(): Boolean;
var
  H: THandle;
begin
  Result := False;
  H := OpenEventW($0002, 0, 'Local\MirrPane.UpdateQuit');
  if H <> 0 then begin
    Result := SetEvent(H) <> 0;
    CloseHandle(H);
  end;
end;

{ Closes a running MirrPane quickly instead of leaving it to Inno Setup's
  Restart Manager: a close-to-tray setting hides the window on WM_CLOSE, and
  Restart Manager then waits about 30 seconds before forcing the process out.
  Ask a current build to exit through its update event first. Older builds
  have no event, so they get a polite window close with time to save settings
  and finish a recording; a close-to-tray build only hides its window there
  and is then terminated. Windowless leftovers (an orphaned receiver child)
  are always force-stopped so they cannot keep the executable or FFmpeg DLLs
  locked. }
procedure CloseRunningMirrPane();
var
  I, Code, Waits: Integer;
begin
  if SignalUpdateQuit() then begin
    Log('Asked running MirrPane to exit through its update event.');
    for I := 1 to 150 do begin
      if not CheckForMutexes('Local\MirrPane.UI') then
        Break;
      Sleep(100);
    end;
  end;
  if CheckForMutexes('Local\MirrPane.UI') then begin
    Code := TaskKill('/IM MirrPane.exe');
    Log('Asked running MirrPane to close its window (taskkill result ' + IntToStr(Code) + ').');
    if CloseToTrayEnabled() then
      Waits := 10  { 1 second: the window hides instead of exiting }
    else
      Waits := 120; { 12 seconds: covers recording stop and an MP4 conversion }
    for I := 1 to Waits do begin
      if not CheckForMutexes('Local\MirrPane.UI') then
        Break;
      Sleep(100);
    end;
  end;
  if CheckForMutexes('Local\MirrPane.UI') then begin
    Log('MirrPane did not exit gracefully; terminating it.');
    TaskKill('/F /IM MirrPane.exe');
    for I := 1 to 20 do begin
      if not CheckForMutexes('Local\MirrPane.UI') then
        Break;
      Sleep(100);
    end;
  end else begin
    { No UI instance is left, but a windowless receiver child from an earlier
      crash holds the executable and FFmpeg DLLs too; stop any that remain. }
    TaskKill('/F /IM MirrPane.exe');
  end;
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
  { A fresh install has no installed copy to close; skip the taskkill-based
    close so a portable or demo MirrPane running in this session is left
    alone. }
  if FileExists(ExpandConstant('{app}\{#AppExe}')) then begin
    CloseRunningMirrPane();
    if CheckForMutexes('Local\MirrPane.UI') then begin
      Result := 'Setup could not close the running MirrPane. Close it and run Setup again.';
      Exit;
    end;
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
    Result := 'Setup cannot update the virtual camera component because ' + VcamDllPath +
      ' cannot be moved aside. Close the application using it and run Setup again.';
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
