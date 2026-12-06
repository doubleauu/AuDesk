; AuDesk Host installer for Inno Setup 6.

#define MyAppName "AuDesk Host"
#ifndef MyAppVersion
#define MyAppVersion "0.2.5"
#endif
#define MyAppPublisher "AuDesk"
#ifndef StageDir
#define StageDir AddBackslash(SourcePath) + "..\..\dist"
#endif

; Pinned official ClassicOldSong/Apollo Windows installer metadata (must match Install-Apollo.ps1).
#define OfficialApolloVersion "v0.4.6"
#define OfficialApolloFileName "Apollo-0.4.6.exe"
#define OfficialApolloUrl "https://github.com/ClassicOldSong/Apollo/releases/download/v0.4.6/Apollo-0.4.6.exe"
#define OfficialApolloCnbUrl "https://cnb.cool/doubleauu/AuDesk/-/releases/download/deps-v1/Apollo-0.4.6.exe"
#define OfficialApolloSha256 "42b2aefaacb3474511517a56b96ee9f0517f30ac38b5dd2fda9fd5b478f5021a"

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
OutputDir={#StageDir}
OutputBaseFilename=AuDesk-Host-Setup
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
CloseApplications=no
SetupIconFile=..\ui\build\windows\icon.ico

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"
#ifdef ChineseMessagesFile
Name: "chinesesimp"; MessagesFile: "{#ChineseMessagesFile}"
#endif

[Tasks]
Name: "installapollo"; Description: "Download and install official Apollo {#OfficialApolloVersion} / 在线下载并安装官方 Apollo {#OfficialApolloVersion}"; Check: ShouldOfferApolloInstall
Name: "desktopicon"; Description: "Create a desktop shortcut / 创建桌面快捷方式"; Flags: unchecked
Name: "configurehooks"; Description: "Configure Apollo hooks / 配置 Apollo 钩子"; Flags: unchecked

[Dirs]
Name: "{app}"; Flags: uninsalwaysuninstall

; PrepareToInstall extracts the payload to {tmp}. PowerShell owns binary deployment.
[Files]
Source: "Install-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Install-Apollo.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Stop-AuDeskExecutables.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "..\wg\Firewall-AuDesk.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Uninstall-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "{#StageDir}\audesk-host-service.exe"; Flags: dontcopy
Source: "{#StageDir}\audesk-hook.exe"; Flags: dontcopy
Source: "{#StageDir}\audesk-host-ui.exe"; Flags: dontcopy
#if FileExists(StageDir + "\wireguard\wireguard.exe") && FileExists(StageDir + "\wireguard\wg.exe")
Source: "{#StageDir}\wireguard\wireguard.exe"; Flags: dontcopy
Source: "{#StageDir}\wireguard\wg.exe"; Flags: dontcopy
#define BundleWireGuard
#else
#ifndef AllowUnbundledWireGuard
#error "Missing dist\wireguard binaries. Run Stage-WireGuard.ps1 first or define AllowUnbundledWireGuard."
#endif
#endif

[Icons]
Name: "{group}\AuDesk Host"; Filename: "{app}\audesk-host-ui.exe"
Name: "{autodesktop}\AuDesk Host"; Filename: "{app}\audesk-host-ui.exe"; Tasks: desktopicon

[Run]
Filename: "{app}\audesk-host-ui.exe"; Description: "Launch AuDesk Host / 启动 AuDesk Host"; Flags: nowait postinstall skipifsilent runasoriginaluser; Check: DidHostInstallSucceed

[UninstallRun]
Filename: "{sys}\WindowsPowerShell\v1.0\powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\scripts\Uninstall-AuDeskHost.ps1"" -InstallDir ""{app}"""; Flags: runhidden waituntilterminated; RunOnceId: "AuDeskHostUninstall"

[Code]
const
  OfficialApolloVersion  = '{#OfficialApolloVersion}';
  OfficialApolloFileName = '{#OfficialApolloFileName}';
  OfficialApolloUrl      = '{#OfficialApolloUrl}';
  OfficialApolloCnbUrl   = '{#OfficialApolloCnbUrl}';
  OfficialApolloSha256   = '{#OfficialApolloSha256}';

var
  HostInstallSucceeded: Boolean;
  ApolloSourcePage: TInputQueryWizardPage;
  ApolloDownloadPage: TDownloadWizardPage;
  ApolloBrowseButton: TNewButton;
  PreparedApolloInstaller: String;
  ApolloInstallSkipped: Boolean;
  ApolloWarningMsg: String;

function DidHostInstallSucceed: Boolean;
begin
  Result := HostInstallSucceeded;
end;

function ExtractExePathFromCommand(const Cmd: String): String;
var
  S: String;
  P: Integer;
begin
  S := Trim(Cmd);
  if S = '' then
  begin
    Result := '';
    Exit;
  end;
  if S[1] = '"' then
  begin
    Delete(S, 1, 1);
    P := Pos('"', S);
    if P > 0 then
      Result := Copy(S, 1, P - 1)
    else
      Result := S;
  end
  else
  begin
    P := Pos(' ', S);
    if P > 0 then
      Result := Copy(S, 1, P - 1)
    else
      Result := S;
  end;
end;

function IsApolloInstalled: Boolean;
var
  CustomDir, UninstallStr, ExePath: String;
begin
  Result := False;
  if RegKeyExists(HKLM, 'SYSTEM\CurrentControlSet\Services\ApolloService') then
  begin
    Result := True;
    Exit;
  end;

  CustomDir := Trim(GetEnv('APOLLO_INSTALL_DIR'));
  if (CustomDir <> '') and FileExists(AddBackslash(CustomDir) + 'sunshine.exe') then
  begin
    Result := True;
    Exit;
  end;

  if FileExists(ExpandConstant('{autopf}\Apollo\sunshine.exe')) then
  begin
    Result := True;
    Exit;
  end;

  if RegQueryStringValue(HKLM, 'SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\Apollo', 'UninstallString', UninstallStr) or
     RegQueryStringValue(HKLM32, 'SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\Apollo', 'UninstallString', UninstallStr) then
  begin
    ExePath := ExtractExePathFromCommand(UninstallStr);
    if (ExePath <> '') and FileExists(ExePath) then
    begin
      Result := True;
      Exit;
    end;
  end;
end;

function ShouldOfferApolloInstall: Boolean;
begin
  Result := not IsApolloInstalled;
end;

function RedactUrlForLog(const Url: String): String;
var
  S, Host: String;
  I, P: Integer;
begin
  Result := '(invalid HTTPS host)';
  S := Trim(Url);
  if CompareText(Copy(S, 1, 8), 'https://') <> 0 then Exit;
  I := 9;
  while (I <= Length(S)) and (Pos(S[I], '/?#') = 0) do I := I + 1;
  Host := Copy(S, 9, I - 9);
  if Host = '' then Exit;
  if Pos('@', Host) > 0 then Exit;
  if Host[1] = '[' then
  begin
    P := Pos(']', Host);
    if P = 0 then Exit;
    Host := Copy(Host, 1, P);
  end
  else
  begin
    P := Pos(':', Host);
    if P > 0 then Host := Copy(Host, 1, P - 1);
  end;
  if Host = '' then Exit;
  for I := 1 to Length(Host) do
    if Pos(Lowercase(Host[I]), 'abcdefghijklmnopqrstuvwxyz0123456789-.[]:') = 0 then Exit;
  Result := 'https://' + Host;
end;

function IsValidHttpsUrl(const Url: String): Boolean;
var
  S: String;
  I: Integer;
begin
  Result := False;
  S := Trim(Url);
  if RedactUrlForLog(S) = '(invalid HTTPS host)' then Exit;
  for I := 1 to Length(S) do
    if (Ord(S[I]) <= 32) or (S[I] = '\') then Exit;
  Result := True;
end;

function VerifyApolloSha256(const FilePath: String; var ActualSha: String): Boolean;
begin
  Result := False;
  ActualSha := '';
  if not FileExists(FilePath) then
    Exit;
  try
    ActualSha := Lowercase(GetSHA256OfFile(FilePath));
    Result := (ActualSha = Lowercase(OfficialApolloSha256));
  except
    Result := False;
  end;
end;

function OnApolloDownloadProgress(const Url, FileName: String; const Progress, ProgressMax: Int64): Boolean;
begin
  if ProgressMax <> 0 then
    Log(Format('Downloading Apollo %s: %d of %d bytes', [FileName, Progress, ProgressMax]))
  else
    Log(Format('Downloading Apollo %s: %d bytes', [FileName, Progress]));
  Result := True;
end;

procedure OnApolloBrowseClick(Sender: TObject);
var
  FileName: String;
begin
  FileName := Trim(ApolloSourcePage.Values[1]);
  if GetOpenFileName(
    'Select official Apollo installer / 选择本地官方 Apollo 安装包',
    FileName,
    ExtractFileDir(FileName),
    'Apollo Installer (*.exe)|*.exe|All Files (*.*)|*.*',
    'exe'
  ) then
  begin
    ApolloSourcePage.Values[1] := FileName;
  end;
end;

procedure InitializeWizard;
var
  ParamUrl, ParamLocal, AdjacentInstaller: String;
  ButtonWidth: Integer;
begin
  PreparedApolloInstaller := '';
  ApolloInstallSkipped := False;
  ApolloWarningMsg := '';

  ApolloSourcePage := CreateInputQueryPage(
    wpSelectTasks,
    'Apollo Download Source / Apollo 安装源设置',
    'Optional mirror URL or local installer for official Apollo ' + OfficialApolloVersion + ' / 可选自定义镜像或本地安装包',
    'Leave both fields blank to download official Apollo ' + OfficialApolloVersion + ' (GitHub with CNB China mirror fallback, SHA-256 verified).' + #13#10 +
    '两项均留空将优先从官方源下载，失败时自动回退至 CNB 中国大陆镜像（强制校验官方 SHA-256）。'
  );
  ApolloSourcePage.Add('Custom HTTPS mirror URL (optional) / 自定义 HTTPS 镜像地址（可选）：', False);
  ApolloSourcePage.Add('Local ' + OfficialApolloFileName + ' path (optional) / 本地安装包路径（离线兜底，可选）：', False);

  ButtonWidth := ScaleX(84);
  ApolloSourcePage.Edits[1].Width := ApolloSourcePage.Edits[1].Width - ButtonWidth - ScaleX(8);
  ApolloBrowseButton := TNewButton.Create(ApolloSourcePage);
  ApolloBrowseButton.Parent := ApolloSourcePage.Surface;
  ApolloBrowseButton.Caption := 'Browse...';
  ApolloBrowseButton.Left := ApolloSourcePage.Edits[1].Left + ApolloSourcePage.Edits[1].Width + ScaleX(8);
  ApolloBrowseButton.Top := ApolloSourcePage.Edits[1].Top - ScaleY(1);
  ApolloBrowseButton.Width := ButtonWidth;
  ApolloBrowseButton.Height := ApolloSourcePage.Edits[1].Height + ScaleY(2);
  ApolloBrowseButton.OnClick := @OnApolloBrowseClick;

  ParamUrl := Trim(ExpandConstant('{param:APOLLOURL|}'));
  if ParamUrl = '' then ParamUrl := Trim(GetEnv('AUDESK_APOLLO_URL'));
  ParamLocal := Trim(ExpandConstant('{param:APOLLOINSTALLER|}'));
  if ParamUrl <> '' then
    ApolloSourcePage.Values[0] := ParamUrl;
  if ParamLocal <> '' then
    ApolloSourcePage.Values[1] := ParamLocal
  else
  begin
    AdjacentInstaller := AddBackslash(ExpandConstant('{src}')) + OfficialApolloFileName;
    if FileExists(AdjacentInstaller) then
      ApolloSourcePage.Values[1] := AdjacentInstaller;
  end;

  ApolloDownloadPage := CreateDownloadPage(
    'Downloading official Apollo / 正在下载官方 Apollo',
    'Downloading and verifying official Apollo ' + OfficialApolloVersion + ' (SHA-256)... / 正在下载并校验官方 Apollo 安装包...',
    @OnApolloDownloadProgress
  );
end;

function ShouldSkipPage(PageID: Integer): Boolean;
begin
  Result := False;
  if PageID = ApolloSourcePage.ID then
    Result := (not ShouldOfferApolloInstall) or (not WizardIsTaskSelected('installapollo'));
end;

function DownloadCustomApollo(const Url: String): Boolean;
var
  UrlFile, Params: String;
  UrlLines: TArrayOfString;
  DownloadCode: Integer;
begin
  Result := False;
  UrlFile := ExpandConstant('{tmp}\apollo-mirror-url.txt');
  try
    SetArrayLength(UrlLines, 1);
    UrlLines[0] := Url;
    if not SaveStringsToUTF8File(UrlFile, UrlLines, False) then Exit;
    Params := '-NoProfile -ExecutionPolicy Bypass -File "' +
      ExpandConstant('{tmp}\Install-Apollo.ps1') + '" -DownloadOnly -DownloadUrlFile "' +
      UrlFile + '" -TempDir "' + ExpandConstant('{tmp}') + '"';
    if Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
      Params, '', SW_HIDE, ewWaitUntilTerminated, DownloadCode) then
      Result := DownloadCode = 0;
  finally
    DeleteFile(UrlFile);
  end;
end;

function PrepareApolloBeforeInstall: Boolean;
var
  MirrorUrl, LocalPath, DownloadedPath, ActualSha, ErrText, MirrorMode, SafeHost: String;
  CandidateUrls: array of String;
  I: Integer;
  DownloadOk: Boolean;
begin
  Result := True;
  PreparedApolloInstaller := '';
  ApolloInstallSkipped := False;
  ApolloWarningMsg := '';

  if (not ShouldOfferApolloInstall) or (not WizardIsTaskSelected('installapollo')) then
    Exit;

  MirrorUrl := Trim(ApolloSourcePage.Values[0]);
  LocalPath := Trim(ApolloSourcePage.Values[1]);

  if LocalPath <> '' then
  begin
    if not FileExists(LocalPath) then
    begin
      ErrText := 'Local Apollo installer not found: ' + LocalPath;
      if WizardSilent then
      begin
        Log(ErrText + ' Skipping Apollo and continuing AuDesk Host installation.');
        ApolloInstallSkipped := True;
        ApolloWarningMsg := ErrText;
        Exit;
      end;
      if MsgBox(
        '未找到指定的本地 Apollo 安装包：' + LocalPath + #13#10#13#10 +
        '是否跳过 Apollo 安装并继续安装 AuDesk Host？（选“否”可返回重新选择）',
        mbConfirmation, MB_YESNO
      ) = IDYES then
      begin
        ApolloInstallSkipped := True;
        ApolloWarningMsg := ErrText;
        Exit;
      end;
      Result := False;
      Exit;
    end;

    if not VerifyApolloSha256(LocalPath, ActualSha) then
    begin
      ErrText := 'Local Apollo installer SHA-256 mismatch (expected ' + OfficialApolloSha256 + ', got ' + ActualSha + ').';
      if WizardSilent then
      begin
        Log(ErrText + ' Skipping Apollo and continuing AuDesk Host installation.');
        ApolloInstallSkipped := True;
        ApolloWarningMsg := ErrText;
        Exit;
      end;
      if MsgBox(
        '本地 Apollo 安装包 SHA-256 校验未通过，已拒绝执行。' + #13#10 +
        '预期：' + OfficialApolloSha256 + #13#10 +
        '实际：' + ActualSha + #13#10#13#10 +
        '是否跳过 Apollo 安装并继续安装 AuDesk Host？（选“否”返回修改）',
        mbError, MB_YESNO
      ) = IDYES then
      begin
        ApolloInstallSkipped := True;
        ApolloWarningMsg := ErrText;
        Exit;
      end;
      Result := False;
      Exit;
    end;

    PreparedApolloInstaller := LocalPath;
    Log('Verified local Apollo installer SHA-256: ' + LocalPath);
    Exit;
  end;

  if MirrorUrl <> '' then
  begin
    if not IsValidHttpsUrl(MirrorUrl) then
    begin
      ErrText := 'Custom Apollo mirror URL must be a valid https:// URL.';
      if WizardSilent then
      begin
        Log(ErrText + ' Skipping Apollo and continuing AuDesk Host installation.');
        ApolloInstallSkipped := True;
        ApolloWarningMsg := ErrText;
        Exit;
      end;
      MsgBox('自定义镜像地址必须是有效的 https:// 地址，请返回修改或留空使用默认双源下载。', mbError, MB_OK);
      Result := False;
      Exit;
    end;
    SetArrayLength(CandidateUrls, 1);
    CandidateUrls[0] := MirrorUrl;
  end
  else
  begin
    MirrorMode := Lowercase(Trim(ExpandConstant('{param:APOLLOMIRROR|auto}')));
    if MirrorMode = 'cnb' then
    begin
      SetArrayLength(CandidateUrls, 2);
      CandidateUrls[0] := OfficialApolloCnbUrl;
      CandidateUrls[1] := OfficialApolloUrl;
    end
    else if MirrorMode = 'github' then
    begin
      SetArrayLength(CandidateUrls, 1);
      CandidateUrls[0] := OfficialApolloUrl;
    end
    else
    begin
      SetArrayLength(CandidateUrls, 2);
      CandidateUrls[0] := OfficialApolloUrl;
      CandidateUrls[1] := OfficialApolloCnbUrl;
    end;
  end;

  DownloadedPath := ExpandConstant('{tmp}\') + OfficialApolloFileName;
  DownloadOk := False;
  ErrText := '';

  ApolloDownloadPage.Show;
  try
    for I := 0 to GetArrayLength(CandidateUrls) - 1 do
    begin
      DeleteFile(DownloadedPath);
      SafeHost := RedactUrlForLog(CandidateUrls[I]);
      try
        Log('Attempting official Apollo download from ' + SafeHost);
        if MirrorUrl <> '' then
        begin
          // Inno's native downloader logs URLs. Keep signed custom URLs out of it.
          if not DownloadCustomApollo(MirrorUrl) then
            RaiseException('Custom Apollo download or checksum verification failed.');
        end
        else
        begin
          ApolloDownloadPage.Clear;
          ApolloDownloadPage.Add(CandidateUrls[I], OfficialApolloFileName, OfficialApolloSha256);
          ApolloDownloadPage.Download;
        end;
        if not VerifyApolloSha256(DownloadedPath, ActualSha) then
          RaiseException('Downloaded Apollo installer SHA-256 mismatch.');
        PreparedApolloInstaller := DownloadedPath;
        DownloadOk := True;
        Log('Downloaded and SHA-256 verified official Apollo installer from ' + SafeHost);
        Break;
      except
        DeleteFile(DownloadedPath);
        if ErrText <> '' then
          ErrText := ErrText + #13#10;
        // Download exceptions can echo the input URL and URLs from redirects.
        ErrText := ErrText + SafeHost + ' (download or SHA-256 verification failed)';
        Log('Apollo download or SHA-256 verification failed for ' + SafeHost);
      end;
    end;
  finally
    ApolloDownloadPage.Hide;
  end;

  if not DownloadOk then
  begin
    if WizardSilent then
    begin
      ApolloInstallSkipped := True;
      ApolloWarningMsg := 'Official Apollo download failed (' + ErrText + '); continued with AuDesk Host installation.';
      Result := True;
    end
    else
    begin
      if MsgBox(
        '官方 Apollo ' + OfficialApolloVersion + ' 在线下载或 SHA-256 校验失败（已尝试所有内置下载源）：' + #13#10 + ErrText + #13#10#13#10 +
        '点击“是”跳过 Apollo 并继续安装 AuDesk Host（稍后可手动安装官方 Apollo）；' + #13#10 +
        '点击“否”返回调整自定义镜像地址或选择本地安装包。',
        mbConfirmation, MB_YESNO
      ) = IDYES then
      begin
        ApolloInstallSkipped := True;
        ApolloWarningMsg := '已跳过官方 Apollo 下载失败并完成 AuDesk Host 安装，稍后请手动安装官方 Apollo。';
        Result := True;
      end
      else
      begin
        Result := False;
      end;
    end;
  end;
end;

function NextButtonClick(CurPageID: Integer): Boolean;
var
  MirrorUrl, LocalPath, ActualSha: String;
begin
  Result := True;

  if CurPageID = ApolloSourcePage.ID then
  begin
    if WizardSilent then Exit;
    MirrorUrl := Trim(ApolloSourcePage.Values[0]);
    LocalPath := Trim(ApolloSourcePage.Values[1]);
    if LocalPath <> '' then
    begin
      if not FileExists(LocalPath) then
      begin
        MsgBox('指定的本地 Apollo 安装包不存在：' + LocalPath, mbError, MB_OK);
        Result := False;
        Exit;
      end;
      if not VerifyApolloSha256(LocalPath, ActualSha) then
      begin
        MsgBox(
          '本地 Apollo 安装包 SHA-256 校验未通过，已拒绝使用。' + #13#10 +
          '预期：' + OfficialApolloSha256 + #13#10 +
          '实际：' + ActualSha,
          mbError, MB_OK
        );
        Result := False;
        Exit;
      end;
    end
    else if (MirrorUrl <> '') and (not IsValidHttpsUrl(MirrorUrl)) then
    begin
      MsgBox('自定义镜像地址必须是有效的 https:// 链接（不支持 http:// 或内嵌凭据）。', mbError, MB_OK);
      Result := False;
      Exit;
    end;
  end;
end;

function HostDataDir: String;
begin
  Result := ExpandConstant('{commonappdata}\AuDeskHost');
end;

function HostPowerShell(const ScriptName: String): String;
begin
  Result := '-NoProfile -ExecutionPolicy Bypass -File "' +
    ExpandConstant('{tmp}\' + ScriptName) + '" -InstallDir "' + ExpandConstant('{app}') +
    '" -DataDir "' + HostDataDir + '"';
end;

function HostPreflightError(const Code: Integer): String;
begin
  if Code = 10 then
    Result := 'Apollo is streaming or its status is unknown (preflight code 10). Disconnect the stream and retry. / Apollo 正在串流或串流状态未知。请断开串流后重试。'
  else
    Result := 'AuDesk Host preflight failed (code ' + IntToStr(Code) + '). Check permissions, destination paths and Apollo status. / AuDesk 主机预检失败。请检查权限、安装路径和 Apollo 状态。';
end;

function RunAuDeskHostInstaller: String;
var
  StageDir, Params, CleanupParams: String;
  ResultCode, CleanupCode, I: Integer;
  IsUpgrade, HadDataDir: Boolean;
  Output: TExecOutput;
begin
  Result := '';
  IsUpgrade := RegKeyExists(HKLM, 'SYSTEM\CurrentControlSet\Services\AuDeskHostService');
  HadDataDir := DirExists(HostDataDir) or DirExists(AddBackslash(HostDataDir) + 'secrets');
  StageDir := ExpandConstant('{tmp}');
  Params := HostPowerShell('Install-AuDeskHost.ps1') + ' -PackagedInstall -BinariesDir "' + StageDir + '"';
  if FileExists(StageDir + '\wireguard.exe') then
    Params := Params + ' -WireGuardBundleDir "' + StageDir + '"';
  if WizardIsTaskSelected('configurehooks') then
    Params := Params + ' -ConfigureApolloHooks';
  // The script verifies and installs the prepared Apollo package only after its
  // final Phase 0 check. A fresh Apollo automatically gets hooks and a restart.
  if (PreparedApolloInstaller <> '') and (not ApolloInstallSkipped) then
    Params := Params + ' -InstallApollo -ApolloInstallerPath "' + PreparedApolloInstaller + '"';

  if not ExecAndCaptureOutput(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    Params, '', SW_HIDE, ewWaitUntilTerminated, ResultCode, Output) then
  begin
    Result := 'Could not start the AuDesk Host installation script.';
    Exit;
  end;

  if (ResultCode = 10) or (ResultCode = 11) then
  begin
    Result := HostPreflightError(ResultCode);
    Exit;
  end;
  if ResultCode <> 0 then
  begin
    Result := 'AuDesk Host installation failed (PowerShell exit ' + IntToStr(ResultCode) + ').';
    if not IsUpgrade then
    begin
      CleanupParams := HostPowerShell('Uninstall-AuDeskHost.ps1');
      if not HadDataDir then
        CleanupParams := CleanupParams + ' -PurgeConfig';
      if not Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
        CleanupParams, '', SW_HIDE, ewWaitUntilTerminated, CleanupCode) or
        (CleanupCode <> 0) then
        Result := Result + ' Automatic cleanup could not be completed.';
    end;
    Exit;
  end;
  for I := 0 to GetArrayLength(Output.StdOut) - 1 do
  begin
    if Pos('Optional official Apollo installation did not complete', Output.StdOut[I]) > 0 then
      ApolloWarningMsg := 'Optional Apollo installation failed. AuDesk Host installation continued.'
    else if (Trim(Output.StdOut[I]) = 'APOLLO_VDD_NOT_CONFIRMED') and (ApolloWarningMsg = '') then
      ApolloWarningMsg := 'Apollo 已安装，但未能确认 SudoVDA 虚拟显示驱动已就绪。请在控制面板的故障恢复页检查驱动状态。';
  end;
  HostInstallSucceeded := True;
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  ResultCode: Integer;
begin
  Result := '';
  if HostInstallSucceeded then Exit;

  try
    ExtractTemporaryFile('Install-AuDeskHost.ps1');
    if not Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
      HostPowerShell('Install-AuDeskHost.ps1') + ' -PreflightOnly', '',
      SW_HIDE, ewWaitUntilTerminated, ResultCode) then
    begin
      Result := 'Could not start the AuDesk Host preflight.';
      Exit;
    end;
    if ResultCode <> 0 then
    begin
      Result := HostPreflightError(ResultCode);
      Exit;
    end;

    ExtractTemporaryFile('Install-Apollo.ps1');
    if not PrepareApolloBeforeInstall then
    begin
      Result := 'Apollo preparation was cancelled. Review the source or skip the optional Apollo task.';
      Exit;
    end;
    ExtractTemporaryFile('Stop-AuDeskExecutables.ps1');
    ExtractTemporaryFile('Firewall-AuDesk.ps1');
    ExtractTemporaryFile('Uninstall-AuDeskHost.ps1');
    ExtractTemporaryFile('audesk-host-service.exe');
    ExtractTemporaryFile('audesk-hook.exe');
    ExtractTemporaryFile('audesk-host-ui.exe');
#ifdef BundleWireGuard
    ExtractTemporaryFile('wireguard.exe');
    ExtractTemporaryFile('wg.exe');
#endif
    Result := RunAuDeskHostInstaller;
  except
    // Avoid surfacing raw downloader or process exception text.
    Result := 'Could not prepare the AuDesk Host installation. Check the installation media and permissions.';
  end;
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if (CurStep = ssPostInstall) and HostInstallSucceeded and (ApolloWarningMsg <> '') and (not WizardSilent) then
  begin
    MsgBox(
      'AuDesk Host 已安装完成。' + #13#10#13#10 + 'Apollo 提示：' + ApolloWarningMsg,
      mbInformation, MB_OK
    );
  end;
end;
