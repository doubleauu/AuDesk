function Request-AuDeskUIExit {
    param([System.Diagnostics.Process]$Process)

    if (-not ('AuDeskInstaller.TrayWindow' -as [type])) {
        Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
using System.Text;

namespace AuDeskInstaller {
    public static class TrayWindow {
        private delegate bool EnumWindowsCallback(IntPtr window, IntPtr data);

        [DllImport("user32.dll")]
        private static extern bool EnumWindows(EnumWindowsCallback callback, IntPtr data);
        [DllImport("user32.dll")]
        private static extern uint GetWindowThreadProcessId(IntPtr window, out uint processId);
        [DllImport("user32.dll", CharSet = CharSet.Unicode)]
        private static extern int GetClassName(IntPtr window, StringBuilder name, int capacity);
        [DllImport("user32.dll")]
        private static extern bool PostMessage(IntPtr window, uint message, IntPtr wParam, IntPtr lParam);

        public static bool RequestExit(int processId) {
            var name = new StringBuilder(64);
            bool posted = false;
            EnumWindows((window, data) => {
                uint owner;
                GetWindowThreadProcessId(window, out owner);
                if (owner != (uint)processId ||
                    GetClassName(window, name, name.Capacity) == 0 ||
                    name.ToString() != "AuDeskHostTrayWndClass") {
                    return true;
                }
                // WM_COMMAND / Quit is understood by both current and older AuDesk trays.
                posted = PostMessage(window, 0x0111, new IntPtr(1003), IntPtr.Zero);
                return !posted;
            }, IntPtr.Zero);
            return posted;
        }
    }
}
'@
    }

    if (-not [AuDeskInstaller.TrayWindow]::RequestExit($Process.Id)) {
        # If no tray window is available, try a normal close on the main window.
        [void]$Process.CloseMainWindow()
    }
}

function Stop-AuDeskExecutables {
    param([Parameter(Mandatory = $true)][string]$InstallDir)

    $uiPath = Join-Path $InstallDir 'audesk-host-ui.exe'
    $hookPath = Join-Path $InstallDir 'audesk-hook.exe'
    $processes = @(Get-Process -Name 'audesk-host-ui', 'audesk-hook' -ErrorAction SilentlyContinue |
        Where-Object { $_.Path -in $uiPath, $hookPath })
    $uiProcesses = @($processes | Where-Object { $_.Path -eq $uiPath -and -not $_.HasExited })
    foreach ($process in $uiProcesses) {
        try {
            Request-AuDeskUIExit -Process $process
        } catch {
            Write-Verbose "Could not request graceful exit for AuDesk UI PID $($process.Id): $_"
        }
    }
    if ($uiProcesses.Count -gt 0) {
        $uiProcesses | Wait-Process -Timeout 3 -ErrorAction SilentlyContinue
    }

    $remaining = @($processes | Where-Object { -not $_.HasExited })
    if ($remaining.Count -gt 0) {
        $remaining | Stop-Process -Force -ErrorAction SilentlyContinue
        $remaining | Wait-Process -Timeout 30 -ErrorAction Stop
    }
}
