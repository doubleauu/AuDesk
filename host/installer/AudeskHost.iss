; AuDesk Host Unified Windows Installer (Inno Setup 6+)
; Optionally place official stable Apollo runtime files in host\installer\apollo-bundle\
; before compiling with ISCC.exe to produce an all-in-one AudeskHost-Setup.exe.

#define MyAppName "AuDesk Host"
#define MyAppVersion "0.1.0"
#define MyAppPublisher "AuDesk"

[Setup]
AppId={{B8A5C3D2-51F7-4B9E-8F4A-72A9E1C04D61}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
AppPublisher={#MyAppPublisher}
DefaultDirName={autopf}\AuDeskHost
DefaultGroupName={#MyAppName}
PrivilegesRequired=admin
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputDir=..\..\dist
OutputBaseFilename=AuDeskHost-Setup-{#MyAppVersion}
Compression=lzma2
SolidCompression=yes
WizardStyle=modern

[Languages]
Name: "chinesesimp"; MessagesFile: "compiler:Languages\ChineseSimplified.isl"
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "创建桌面快捷方式"; GroupDescription: "附加选项:"
Name: "configurehooks"; Description: "配置 Apollo 自动小光标与断开自动锁屏钩子"; GroupDescription: "附加选项:"

; Stage executables in {tmp}\audesk-stage so Install-AuDeskHost.ps1 is the sole layer
; deploying binaries into {app} (prevents same-file Copy-Item failures, #03).
[Files]
Source: "..\..\dist\audesk-host-service.exe"; DestDir: "{tmp}\audesk-stage"; Flags: ignoreversion deleteafterinstall
Source: "..\..\dist\audesk-hook.exe"; DestDir: "{tmp}\audesk-stage"; Flags: ignoreversion deleteafterinstall
Source: "..\..\dist\audesk-host-ui.exe"; DestDir: "{tmp}\audesk-stage"; Flags: ignoreversion deleteafterinstall
Source: "Uninstall-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Install-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion; AfterInstall: RunAuDeskHostInstaller
; Uncomment when bundling official Apollo stable runtime:
; Source: "apollo-bundle\*"; DestDir: "{tmp}\audesk-stage\apollo-bundle"; Flags: ignoreversion recursesubdirs createallsubdirs deleteafterinstall

[Icons]
Name: "{group}\AuDesk Host 控制中心"; Filename: "{app}\audesk-host-ui.exe"
Name: "{autodesktop}\AuDesk Host 控制中心"; Filename: "{app}\audesk-host-ui.exe"; Tasks: desktopicon

[Run]
Filename: "{app}\audesk-host-ui.exe"; Description: "启动 AuDesk Host 控制中心"; Flags: nowait postinstall skipifsilent; Check: DidHostInstallSucceed

[UninstallRun]
Filename: "{sys}\WindowsPowerShell\v1.0\powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\scripts\Uninstall-AuDeskHost.ps1"" -InstallDir ""{app}"""; Flags: runhidden waituntilterminated; RunOnceId: "AuDeskHostUninstall"

[Code]
var
  HostInstallSucceeded: Boolean;

function DidHostInstallSucceed: Boolean;
begin
  Result := HostInstallSucceeded;
end;

procedure RunAuDeskHostInstaller;
var
  ScriptPath, StageDir, AppDir, Params, UninstallParams: String;
  ResultCode, CleanupCode: Integer;
begin
  HostInstallSucceeded := False;
  ScriptPath := ExpandConstant('{app}\scripts\Install-AuDeskHost.ps1');
  StageDir := ExpandConstant('{tmp}\audesk-stage');
  AppDir := ExpandConstant('{app}');

  Params := '-NoProfile -ExecutionPolicy Bypass -File "' + ScriptPath + '" -BinariesDir "' + StageDir + '" -InstallDir "' + AppDir + '"';
  if WizardIsTaskSelected('configurehooks') then
    Params := Params + ' -ConfigureApolloHooks';

  if not Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'), Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode) then
  begin
    RaiseException('无法启动 PowerShell 执行 AuDesk Host 安装脚本。');
  end;

  if ResultCode <> 0 then
  begin
    UninstallParams := '-NoProfile -ExecutionPolicy Bypass -File "' + ExpandConstant('{app}\scripts\Uninstall-AuDeskHost.ps1') + '" -InstallDir "' + AppDir + '"';
    Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'), UninstallParams, '', SW_HIDE, ewWaitUntilTerminated, CleanupCode);
    RaiseException('AuDesk Host 服务安装或启动失败 (PowerShell 退出码 ' + IntToStr(ResultCode) + ')。请确认当前未处于 Apollo 串流中后重试。');
  end;

  HostInstallSucceeded := True;
end;
