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

[Files]
Source: "..\..\dist\audesk-host-service.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\..\dist\audesk-hook.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\..\dist\audesk-host-ui.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "Install-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Uninstall-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
; Uncomment when bundling official Apollo stable runtime:
; Source: "apollo-bundle\*"; DestDir: "{app}\apollo-bundle"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\AuDesk Host 控制中心"; Filename: "{app}\audesk-host-ui.exe"
Name: "{autodesktop}\AuDesk Host 控制中心"; Filename: "{app}\audesk-host-ui.exe"; Tasks: desktopicon

[Run]
Filename: "powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\scripts\Install-AuDeskHost.ps1"" -BinariesDir ""{app}"" -InstallDir ""{app}"""; Flags: runhidden waituntilterminated; Tasks: not configurehooks
Filename: "powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\scripts\Install-AuDeskHost.ps1"" -BinariesDir ""{app}"" -InstallDir ""{app}"" -ConfigureApolloHooks"; Flags: runhidden waituntilterminated; Tasks: configurehooks
Filename: "{app}\audesk-host-ui.exe"; Description: "启动 AuDesk Host 控制中心"; Flags: nowait postinstall skipifsilent

[UninstallRun]
Filename: "powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\scripts\Uninstall-AuDeskHost.ps1"" -InstallDir ""{app}"""; Flags: runhidden waituntilterminated
