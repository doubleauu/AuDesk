function Test-AuDeskFirewallProviderUnavailable {
    param([System.Management.Automation.ErrorRecord]$Record)
    if ($Record.CategoryInfo.Category -eq 'MetadataError' -or
        $Record.FullyQualifiedErrorId -match 'ProviderLoadFailure|InvalidClass|InvalidNamespace|CommandNotFound|0x800410(?:10|0e|11|13)') {
        return $true
    }
    for ($cause = $Record.Exception; $cause; $cause = $cause.InnerException) {
        if ($cause.HResult.ToString('X8') -in @('80041010', '8004100E', '80041011', '80041013')) {
            return $true
        }
        if ($cause -is [Microsoft.Management.Infrastructure.CimException] -and
            ($cause.NativeErrorCode -in @('InvalidClass', 'InvalidNamespace') -or
             $cause.Message -match '0x800410(?:10|0e|11|13)')) {
            return $true
        }
    }
    return $false
}

function New-AuDeskFirewallPolicy {
    New-Object -ComObject HNetCfg.FwPolicy2 -ErrorAction Stop
}

function New-AuDeskComFirewallRule {
    New-Object -ComObject HNetCfg.FWRule -ErrorAction Stop
}

function Test-AuDeskFirewallRuleName {
    param([string]$Name, [string[]]$Patterns)
    foreach ($pattern in $Patterns) {
        if ($Name -like $pattern) { return $true }
    }
    return $false
}

function Remove-AuDeskFirewallRules {
    param([AllowNull()]$Policy, [string[]]$Patterns)
    if ($Policy) {
        # COM exposes the rule's display name as Name.
        $rules = $Policy.Rules
        $names = @(foreach ($rule in $rules) {
            if (Test-AuDeskFirewallRuleName $rule.Name $Patterns) { $rule.Name }
        })
        foreach ($name in $names) { $rules.Remove($name) }
        return
    }
    foreach ($rule in (Get-NetFirewallRule -PolicyStore PersistentStore -ErrorAction Stop)) {
        if ((Test-AuDeskFirewallRuleName $rule.Name $Patterns) -or
            (Test-AuDeskFirewallRuleName $rule.DisplayName $Patterns)) {
            Remove-NetFirewallRule -InputObject $rule -ErrorAction Stop
        }
    }
}

function Add-AuDeskFirewallRule {
    param([AllowNull()]$Policy, [hashtable]$Spec)
    if (-not $Policy) {
        New-NetFirewallRule @Spec -Direction Inbound -Profile Any -Enabled True -ErrorAction Stop | Out-Null
        return
    }
    $rule = New-AuDeskComFirewallRule
    $rule.Name = $Spec.DisplayName
    $rule.Direction = 1 # NET_FW_RULE_DIR_IN
    $rule.Profiles = 0x7fffffff # NET_FW_PROFILE2_ALL
    $rule.Action = if ($Spec.Action -eq 'Block') { 0 } else { 1 }
    $rule.Protocol = @{ TCP = 6; UDP = 17; ICMPv4 = 1 }[$Spec.Protocol]
    if ($Spec.LocalPort) { $rule.LocalPorts = $Spec.LocalPort -join ',' }
    if ($Spec.IcmpType) { $rule.IcmpTypesAndCodes = "$($Spec.IcmpType):*" }
    if ($Spec.InterfaceAlias) { $rule.Interfaces = [object[]]@($Spec.InterfaceAlias) }
    if ($Spec.RemoteAddress -eq 'LocalSubnet4') {
        # COM accepts LocalSubnet but not LocalSubnet4. The IPv4 destination
        # range keeps the rule IPv4-only while retaining the dynamic scope.
        $rule.RemoteAddresses = 'LocalSubnet'
        $rule.LocalAddresses = '0.0.0.0-255.255.255.255'
    } elseif ($Spec.RemoteAddress) {
        $rule.RemoteAddresses = $Spec.RemoteAddress
    }
    if ($Spec.Program) { $rule.ApplicationName = $Spec.Program }
    $rule.Enabled = $true
    $Policy.Rules.Add($rule)
}

function Assert-AuDeskFirewallBlock {
    param([AllowNull()]$Policy, [hashtable]$Spec)
    if ($Policy) {
        if ($Policy.LocalPolicyModifyState -ne 0) {
            throw 'Windows Firewall policy does not apply local inbound rules.'
        }
        $rule = $Policy.Rules.Item($Spec.DisplayName)
        $ports = @(($rule.LocalPorts -split ',') | Sort-Object)
        $expected = @($Spec.LocalPort | ForEach-Object { [string]$_ } | Sort-Object)
        if (-not $rule.Enabled -or $rule.Action -ne 0 -or $rule.Direction -ne 1 -or
            $rule.Protocol -ne 6 -or $rule.Profiles -ne 0x7fffffff -or ($ports -join ',') -ne ($expected -join ',') -or
            (@($rule.Interfaces) -join ',') -ne $Spec.InterfaceAlias) {
            throw 'The WireGuard management-port block could not be verified through Windows Firewall.'
        }
        return
    }
    $rule = Get-NetFirewallRule -PolicyStore ActiveStore -Name $Spec.Name -ErrorAction Stop
    if (-not $rule -or $rule.Enabled -ne 'True' -or $rule.Action -ne 'Block') {
        throw 'The WireGuard management-port block is missing from the active firewall policy.'
    }
}

function Invoke-AuDeskFirewallOperation {
    param([string[]]$Remove, [hashtable[]]$Add, [string[]]$WithdrawOnFailure, [AllowNull()]$Policy)
    try {
        Remove-AuDeskFirewallRules -Policy $Policy -Patterns $Remove
        foreach ($spec in $Add) {
            Add-AuDeskFirewallRule -Policy $Policy -Spec $spec
            if ($spec.Action -eq 'Block') { Assert-AuDeskFirewallBlock -Policy $Policy -Spec $spec }
        }
    } catch {
        $failure = $_
        if ($WithdrawOnFailure) {
            try { Remove-AuDeskFirewallRules -Policy $Policy -Patterns $WithdrawOnFailure } catch {
                if (-not $Policy -and (Test-AuDeskFirewallProviderUnavailable $failure)) { throw $failure }
                throw "Windows Firewall update and withdrawal of WireGuard allows failed: $($failure.Exception.Message) / $($_.Exception.Message)"
            }
        }
        throw $failure
    }
}

function Set-AuDeskFirewallRules {
    param([string[]]$Remove, [hashtable[]]$Add, [string[]]$WithdrawOnFailure)
    try {
        # Enumerating the persistent store distinguishes a missing rule from broken CIM.
        Invoke-AuDeskFirewallOperation -Remove $Remove -Add $Add -WithdrawOnFailure $WithdrawOnFailure
    } catch {
        if (-not (Test-AuDeskFirewallProviderUnavailable $_)) { throw }
        try {
            $policy = New-AuDeskFirewallPolicy
            if (-not $policy) { throw 'Firewall COM policy is unavailable.' }
            Invoke-AuDeskFirewallOperation -Remove $Remove -Add $Add -WithdrawOnFailure $WithdrawOnFailure -Policy $policy
        } catch {
            throw "NetSecurity is unavailable and Windows Firewall COM failed: $($_.Exception.Message)"
        }
    }
}

$AuDeskHostFirewallNames = @(
    'AuDesk-Host-ICE-UDP-Wireless', 'AuDesk-Host-ICE-UDP-Wired',
    'AuDesk-Host-LAN-Probe-49017', 'AuDesk Host LAN Probe'
)
