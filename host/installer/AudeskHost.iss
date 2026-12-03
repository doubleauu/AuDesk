; AuDesk Host Unified Windows Installer (Inno Setup 6+)
; Optionally place official stable Apollo runtime files in host\installer\apollo-bundle\
; before compiling with ISCC.exe to produce an all-in-one AudeskHost-Setup.exe.

#define MyAppName "AuDesk Host"
#define MyAppVersion "0.2.0"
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
#if FileExists("..\..\dist\wireguard\wireguard.exe") && FileExists("..\..\dist\wireguard\wg.exe")
Source: "..\..\dist\wireguard\wireguard.exe"; DestDir: "{tmp}\audesk-stage\wireguard"; Flags: ignoreversion deleteafterinstall
Source: "..\..\dist\wireguard\wg.exe"; DestDir: "{tmp}\audesk-stage\wireguard"; Flags: ignoreversion deleteafterinstall
#else
#ifndef AllowUnbundledWireGuard
#error "Missing dist\wireguard binaries. Run Stage-WireGuard.ps1 first or define AllowUnbundledWireGuard."
#endif
#endif
Source: "Uninstall-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Install-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion; AfterInstall: RunAuDeskHostInstaller
; Uncomment when bundling official Apollo stable runtime:
; Source: "apollo-bundle\*"; DestDir: "{tmp}\audesk-stage\apollo-bundle"; Flags: ignoreversion recursesubdirs createallsubdirs deleteafterinstall

[Icons]
Name: "{group}\AuDesk Host 控制中心"; Filename: "{app}\audesk-host-ui.exe"
Name: "{autodesktop}\AuDesk Host 控制中心"; Filename: "{app}\audesk-host-ui.exe"; Tasks: desktopicon

[Run]
Filename: "{app}\audesk-host-ui.exe"; Description: "启动 AuDesk Host 控制中心"; Flags: nowait postinstall skipifsilent runasoriginaluser; Check: DidHostInstallSucceed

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
  ScriptPath, StageDir, AppDir, Params, UninstallParams, ErrMsg: String;
  ResultCode, CleanupCode: Integer;
  IsUpgrade: Boolean;
begin
  HostInstallSucceeded := False;
  IsUpgrade := RegKeyExists(HKLM, 'SYSTEM\CurrentControlSet\Services\AuDeskHostService');
  ScriptPath := ExpandConstant('{app}\scripts\Install-AuDeskHost.ps1');
  StageDir := ExpandConstant('{tmp}\audesk-stage');
  AppDir := ExpandConstant('{app}');

  Params := '-NoProfile -ExecutionPolicy Bypass -File "' + ScriptPath + '" -BinariesDir "' + StageDir + '" -InstallDir "' + AppDir + '"';
  if FileExists(StageDir + '\wireguard\wireguard.exe') then
    Params := Params + ' -WireGuardBundleDir "' + StageDir + '\wireguard"';
  if WizardIsTaskSelected('configurehooks') then
    Params := Params + ' -ConfigureApolloHooks';

  if not Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'), Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode) then
  begin
    RaiseException('无法启动 PowerShell 执行 AuDesk Host 安装脚本。');
  end;

  if ResultCode <> 0 then
  begin
    // P0 #03 FIX: NEVER run Uninstall-AuDeskHost.ps1 on an upgrade failure OR on a zero-mutation
    // preflight exit (exit code 10 = active Apollo stream, 11 = preflight error). Only roll back
    // partial state if a brand-new fresh install failed AFTER starting system mutations.
    if ResultCode = 10 then
    begin
      RaiseException('检测到当前正在进行 Apollo 串流（或无法确认串流空闲），已中止安装/升级并保持原有环境不变。请断开串流后重试。');
    end;
    if ResultCode = 11 then
    begin
      RaiseException('安装前预检未通过（退出码 11），未修改系统服务或现有配置。');
    end;
    if IsUpgrade then
    begin
      RaiseException('AuDesk Host 升级失败（PowerShell 退出码 ' + IntToStr(ResultCode) + '），已保留现有服务与配置，未执行卸载。');
    end;

    UninstallParams := '-NoProfile -ExecutionPolicy Bypass -File "' + ExpandConstant('{app}\scripts\Uninstall-AuDeskHost.ps1') + '" -InstallDir "' + AppDir + '"';
    ErrMsg := 'AuDesk Host 全新安装失败（PowerShell 退出码 ' + IntToStr(ResultCode) + '）。';
    if not Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'), UninstallParams, '', SW_HIDE, ewWaitUntilTerminated, CleanupCode) or (CleanupCode <> 0) then
    begin
      ErrMsg := ErrMsg + ' 自动清理回滚未完全成功（退出码 ' + IntToStr(CleanupCode) + '），请手工检查服务与防火墙规则。';
    end;
    RaiseException(ErrMsg);
  end;

  HostInstallSucceeded := True;
end;
