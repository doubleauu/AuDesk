; AuDesk Host installer for Inno Setup 6.

#define MyAppName "AuDesk Host"
#ifndef MyAppVersion
#define MyAppVersion "0.2.2"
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

; Stage executables in {tmp}\audesk-stage so Install-AuDeskHost.ps1 is the sole layer
; deploying binaries into {app} (prevents same-file Copy-Item failures, #03).
[Files]
Source: "{#StageDir}\audesk-host-service.exe"; DestDir: "{tmp}\audesk-stage"; Flags: ignoreversion deleteafterinstall
Source: "{#StageDir}\audesk-hook.exe"; DestDir: "{tmp}\audesk-stage"; Flags: ignoreversion deleteafterinstall
Source: "{#StageDir}\audesk-host-ui.exe"; DestDir: "{tmp}\audesk-stage"; Flags: ignoreversion deleteafterinstall
#if FileExists(StageDir + "\wireguard\wireguard.exe") && FileExists(StageDir + "\wireguard\wg.exe")
Source: "{#StageDir}\wireguard\wireguard.exe"; DestDir: "{tmp}\audesk-stage\wireguard"; Flags: ignoreversion deleteafterinstall
Source: "{#StageDir}\wireguard\wg.exe"; DestDir: "{tmp}\audesk-stage\wireguard"; Flags: ignoreversion deleteafterinstall
#else
#ifndef AllowUnbundledWireGuard
#error "Missing dist\wireguard binaries. Run Stage-WireGuard.ps1 first or define AllowUnbundledWireGuard."
#endif
#endif
Source: "Install-Apollo.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Stop-AuDeskExecutables.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Uninstall-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion
Source: "Install-AuDeskHost.ps1"; DestDir: "{app}\scripts"; Flags: ignoreversion; AfterInstall: RunAuDeskHostInstaller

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
  ApolloPreparedAttempted: Boolean;
  ApolloInstallSkipped: Boolean;
  ApolloFreshInstalled: Boolean;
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

function IsValidHttpsUrl(const Url: String): Boolean;
var
  S: String;
begin
  S := Trim(Url);
  Result := (Length(S) > 8) and
            (CompareText(Copy(S, 1, 8), 'https://') = 0) and
            (Pos(' ', S) = 0) and
            (Pos(#9, S) = 0) and
            (Pos('@', Copy(S, 9, Length(S))) = 0);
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
  ApolloPreparedAttempted := False;
  ApolloInstallSkipped := False;
  ApolloFreshInstalled := False;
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

function PrepareApolloBeforeInstall: Boolean;
var
  MirrorUrl, LocalPath, DownloadedPath, ActualSha, ErrText, MirrorMode: String;
  CandidateUrls: array of String;
  I: Integer;
  DownloadOk: Boolean;
begin
  Result := True;
  ApolloPreparedAttempted := True;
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
      ApolloPreparedAttempted := False;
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
      ApolloPreparedAttempted := False;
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
      ApolloPreparedAttempted := False;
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
      ApolloDownloadPage.Clear;
      ApolloDownloadPage.Add(CandidateUrls[I], OfficialApolloFileName, OfficialApolloSha256);
      try
        Log('Attempting official Apollo download from: ' + CandidateUrls[I]);
        ApolloDownloadPage.Download;
        if not VerifyApolloSha256(DownloadedPath, ActualSha) then
          RaiseException('Downloaded Apollo installer SHA-256 mismatch.');
        PreparedApolloInstaller := DownloadedPath;
        DownloadOk := True;
        Log('Downloaded and SHA-256 verified official Apollo installer from ' + CandidateUrls[I]);
        Break;
      except
        DeleteFile(DownloadedPath);
        if ErrText <> '' then
          ErrText := ErrText + #13#10;
        ErrText := ErrText + CandidateUrls[I] + ' -> ' + GetExceptionMessage;
        Log('Apollo download/verification failed for ' + CandidateUrls[I] + ': ' + GetExceptionMessage);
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
        ApolloPreparedAttempted := False;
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
  end
  else if CurPageID = wpReady then
  begin
    Result := PrepareApolloBeforeInstall;
  end;
end;

procedure InstallVerifiedApolloIfPrepared;
var
  ActualSha: String;
  ApolloCode, Attempt: Integer;
begin
  ApolloFreshInstalled := False;
  if (PreparedApolloInstaller = '') or ApolloInstallSkipped or IsApolloInstalled then
    Exit;

  if not VerifyApolloSha256(PreparedApolloInstaller, ActualSha) then
  begin
    ApolloWarningMsg := 'Apollo 安装包执行前复核 SHA-256 失败，已跳过 Apollo 安装并继续安装 AuDesk Host。';
    Log(ApolloWarningMsg);
    Exit;
  end;

  Log('Launching official Apollo installer silently: ' + PreparedApolloInstaller);
  if not Exec(PreparedApolloInstaller, '/S', '', SW_HIDE, ewWaitUntilTerminated, ApolloCode) then
  begin
    ApolloWarningMsg := '无法启动官方 Apollo 安装程序，已跳过并继续安装 AuDesk Host，稍后请手动安装官方 Apollo。';
    Log(ApolloWarningMsg);
    Exit;
  end;

  if ApolloCode <> 0 then
  begin
    ApolloWarningMsg := '官方 Apollo 安装程序返回退出码 ' + IntToStr(ApolloCode) + '，已继续安装 AuDesk Host，稍后请检查或手动安装官方 Apollo。';
    Log(ApolloWarningMsg);
    Exit;
  end;

  for Attempt := 1 to 30 do
  begin
    if IsApolloInstalled then
    begin
      ApolloFreshInstalled := True;
      Log('Verified official Apollo installation completed.');
      Break;
    end;
    Sleep(500);
  end;

  if not ApolloFreshInstalled then
  begin
    ApolloWarningMsg := '官方 Apollo 安装程序已退出，但未检测到 ApolloService 或 sunshine.exe，已继续安装 AuDesk Host。';
    Log(ApolloWarningMsg);
  end;
end;

procedure RunAuDeskHostInstaller;
var
  ScriptPath, StageDir, AppDir, Params, UninstallParams, ErrMsg: String;
  ResultCode, CleanupCode: Integer;
  IsUpgrade: Boolean;
begin
  HostInstallSucceeded := False;
  IsUpgrade := RegKeyExists(HKLM, 'SYSTEM\CurrentControlSet\Services\AuDeskHostService');

  // Install verified official Apollo first so ApolloService, SudoVDA and config directory exist before AuDesk hooks run.
  InstallVerifiedApolloIfPrepared;

  ScriptPath := ExpandConstant('{app}\scripts\Install-AuDeskHost.ps1');
  StageDir := ExpandConstant('{tmp}\audesk-stage');
  AppDir := ExpandConstant('{app}');

  Params := '-NoProfile -ExecutionPolicy Bypass -File "' + ScriptPath + '" -BinariesDir "' + StageDir + '" -InstallDir "' + AppDir + '"';
  if FileExists(StageDir + '\wireguard\wireguard.exe') then
    Params := Params + ' -WireGuardBundleDir "' + StageDir + '\wireguard"';
  if WizardIsTaskSelected('configurehooks') then
  begin
    Params := Params + ' -ConfigureApolloHooks';
    if ApolloFreshInstalled then
      Params := Params + ' -RestartFreshApollo';
  end;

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

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if (CurStep = ssInstall) and (not ApolloPreparedAttempted) then
  begin
    PrepareApolloBeforeInstall;
  end;
  if (CurStep = ssPostInstall) and HostInstallSucceeded and (ApolloWarningMsg <> '') and (not WizardSilent) then
  begin
    MsgBox(
      'AuDesk Host 已安装完成。' + #13#10#13#10 + 'Apollo 提示：' + ApolloWarningMsg,
      mbInformation, MB_OK
    );
  end;
end;
