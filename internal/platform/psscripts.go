package platform

// Windows PowerShell scripts. They are only executed on Windows (powershell_windows.go)
// but live in an untagged file so their structure can be unit-tested everywhere.
// Untrusted strings reach scripts only through environment variables (CHIMERALINK_*) or
// stdin, never by interpolation into the source. Scripts write results as raw UTF-8
// bytes to stdout (Write-Utf8), independent of the console code page. They contain no
// backtick characters (they are Go raw strings), so newlines are written as [char]10.

// psPrologue and psEpilogue wrap every script: errors terminate the script, are
// written to stderr and produce exit code 1.
const psPrologue = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
function Write-Utf8([string]$s) {
	$o = [Console]::OpenStandardOutput()
	$b = [System.Text.Encoding]::UTF8.GetBytes($s)
	$o.Write($b, 0, $b.Length)
	$o.Flush()
}
try {
`

const psEpilogue = `
} catch {
	[Console]::Error.WriteLine($_.Exception.Message)
	exit 1
}
exit 0
`

// powerShellArgs returns the command-line arguments that run script.
func powerShellArgs(script string, sta bool) []string {
	args := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-OutputFormat", "Text"}
	if sta {
		args = append(args, "-STA")
	}
	return append(args, "-EncodedCommand", encodePowerShell(psPrologue+script+psEpilogue))
}

// psToast shows a ToastGeneric notification. Env: CHIMERALINK_TITLE, CHIMERALINK_BODY,
// CHIMERALINK_URL (optional protocol activation), CHIMERALINK_APPID.
const psToast = `$null = [Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime]
$null = [Windows.UI.Notifications.ToastNotification, Windows.UI.Notifications, ContentType = WindowsRuntime]
$null = [Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime]
$title = [System.Security.SecurityElement]::Escape([string]$env:CHIMERALINK_TITLE)
$body = [System.Security.SecurityElement]::Escape([string]$env:CHIMERALINK_BODY)
$launch = ''
if ($env:CHIMERALINK_URL) {
	$launch = ' activationType="protocol" launch="' + [System.Security.SecurityElement]::Escape([string]$env:CHIMERALINK_URL) + '"'
}
$xml = '<toast' + $launch + '><visual><binding template="ToastGeneric"><text>' + $title + '</text><text>' + $body + '</text></binding></visual></toast>'
$doc = New-Object Windows.Data.Xml.Dom.XmlDocument
$doc.LoadXml($xml)
$toast = New-Object Windows.UI.Notifications.ToastNotification $doc
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier([string]$env:CHIMERALINK_APPID).Show($toast)
`

// psSetClipboard reads UTF-8 text from stdin and puts it on the clipboard (STA).
// Empty input clears the clipboard.
const psSetClipboard = `Add-Type -AssemblyName System.Windows.Forms
$ms = New-Object System.IO.MemoryStream
[Console]::OpenStandardInput().CopyTo($ms)
$text = [System.Text.Encoding]::UTF8.GetString($ms.ToArray())
if ($text.Length -eq 0) {
	[System.Windows.Forms.Clipboard]::Clear()
} else {
	[System.Windows.Forms.Clipboard]::SetText($text, [System.Windows.Forms.TextDataFormat]::UnicodeText)
}
`

// psGetClipboard writes the clipboard text as UTF-8 to stdout (STA).
const psGetClipboard = `Add-Type -AssemblyName System.Windows.Forms
$text = [System.Windows.Forms.Clipboard]::GetText([System.Windows.Forms.TextDataFormat]::UnicodeText)
if ($text) { Write-Utf8 $text }
`

// psDialogOwner creates a hidden TopMost owner window so dialogs open in front.
const psDialogOwner = `Add-Type -AssemblyName System.Windows.Forms
[System.Windows.Forms.Application]::EnableVisualStyles()
$owner = New-Object System.Windows.Forms.Form
$owner.TopMost = $true
`

// psPickFiles shows a multi-select OpenFileDialog; prints one path per line.
// Env: CHIMERALINK_TITLE.
const psPickFiles = psDialogOwner + `$dlg = New-Object System.Windows.Forms.OpenFileDialog
$dlg.Title = [string]$env:CHIMERALINK_TITLE
$dlg.Multiselect = $true
$dlg.CheckFileExists = $true
$dlg.Filter = 'All files (*.*)|*.*'
try {
	if ($dlg.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) {
		$out = ''
		foreach ($f in $dlg.FileNames) { $out += $f + [char]10 }
		Write-Utf8 $out
	}
} finally {
	$dlg.Dispose()
	$owner.Dispose()
}
`

// psPickFolder shows a FolderBrowserDialog; prints the chosen folder.
// Env: CHIMERALINK_TITLE, CHIMERALINK_NEWFOLDER ("1" shows the "Make New Folder" button).
const psPickFolder = psDialogOwner + `$dlg = New-Object System.Windows.Forms.FolderBrowserDialog
$dlg.Description = [string]$env:CHIMERALINK_TITLE
$dlg.ShowNewFolderButton = ($env:CHIMERALINK_NEWFOLDER -eq '1')
try {
	if ($dlg.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK -and $dlg.SelectedPath) {
		Write-Utf8 ($dlg.SelectedPath + [char]10)
	}
} finally {
	$dlg.Dispose()
	$owner.Dispose()
}
`

// psNetProfiles prints the connected network profiles as JSON
// ([{"Name":"…","Category":"Public"}]).
const psNetProfiles = `$list = @(Get-NetConnectionProfile -ErrorAction SilentlyContinue | ForEach-Object {
	[pscustomobject]@{ Name = [string]$_.Name; Category = [string]$_.NetworkCategory }
})
Write-Utf8 (ConvertTo-Json -InputObject $list -Compress)
`

// psShortcuts creates .lnk files with WScript.Shell. Env: CHIMERALINK_SHORTCUTS, a JSON
// array of {path,target,args,dir,icon,desc}.
const psShortcuts = `$items = ConvertFrom-Json ([string]$env:CHIMERALINK_SHORTCUTS)
$shell = New-Object -ComObject WScript.Shell
foreach ($item in $items) {
	$lnk = $shell.CreateShortcut([string]$item.path)
	$lnk.TargetPath = [string]$item.target
	$lnk.Arguments = [string]$item.args
	$lnk.WorkingDirectory = [string]$item.dir
	$lnk.IconLocation = [string]$item.icon
	$lnk.Description = [string]$item.desc
	$lnk.Save()
}
`

// psFirewallOuter starts the elevated firewall script (UAC prompt) and waits for it.
// Env: CHIMERALINK_PS (powershell.exe path), CHIMERALINK_ARGS (its arguments). Exit codes:
// 1223 = the user declined the UAC prompt, 2 = the elevated script failed.
const psFirewallOuter = `$psi = New-Object System.Diagnostics.ProcessStartInfo
$psi.FileName = [string]$env:CHIMERALINK_PS
$psi.Arguments = [string]$env:CHIMERALINK_ARGS
$psi.Verb = 'runas'
$psi.UseShellExecute = $true
$psi.WindowStyle = [System.Diagnostics.ProcessWindowStyle]::Hidden
try {
	$p = [System.Diagnostics.Process]::Start($psi)
} catch {
	$code = 1
	$ex = $_.Exception
	while ($ex) {
		if ($ex -is [System.ComponentModel.Win32Exception] -and $ex.NativeErrorCode -eq 1223) { $code = 1223 }
		$ex = $ex.InnerException
	}
	[Console]::Error.WriteLine($_.Exception.Message)
	exit $code
}
if (-not $p) { exit 2 }
$p.WaitForExit()
if ($p.ExitCode -ne 0) {
	[Console]::Error.WriteLine('The elevated firewall update failed with exit code ' + $p.ExitCode + '.')
	exit 2
}
`

// psFirewallInner runs elevated: it removes every firewall rule whose program is the
// ChimeraLink executable (allow or block, e.g. created by the "Windows Defender Firewall
// has blocked some features" prompt) and adds inbound allow rules for TCP and UDP on
// Private and Domain networks. {{EXE_B64}} is replaced by the base64 (UTF-8) of the
// executable path; base64 cannot break out of the single-quoted string. Kept short
// because it travels on the elevated command line. Not wrapped by psPrologue.
const psFirewallInner = `$ErrorActionPreference='Stop'
$e=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('{{EXE_B64}}'))
$r=@(Get-NetFirewallApplicationFilter|?{$_.Program -and [Environment]::ExpandEnvironmentVariables($_.Program) -ieq $e}|Get-NetFirewallRule)
if($r){$r|Remove-NetFirewallRule}
'TCP','UDP'|%{$null=New-NetFirewallRule -DisplayName ChimeraLink -Direction Inbound -Action Allow -Program $e -Protocol $_ -Profile Private,Domain}
`

// psDeleteAfterExit waits for a process to exit, then deletes the installed files.
// Env: CHIMERALINK_PID, CHIMERALINK_EXE, CHIMERALINK_ICON (optional), CHIMERALINK_DIR (removed only
// when empty).
const psDeleteAfterExit = `$target = 0
if ([int]::TryParse([string]$env:CHIMERALINK_PID, [ref]$target) -and $target -gt 0) {
	Wait-Process -Id $target -Timeout 120 -ErrorAction SilentlyContinue
}
for ($i = 0; $i -lt 30; $i++) {
	if (-not (Test-Path -LiteralPath $env:CHIMERALINK_EXE)) { break }
	try {
		Remove-Item -LiteralPath $env:CHIMERALINK_EXE -Force -ErrorAction Stop
		break
	} catch {
		Start-Sleep -Milliseconds 500
	}
}
if ($env:CHIMERALINK_ICON) { Remove-Item -LiteralPath $env:CHIMERALINK_ICON -Force -ErrorAction SilentlyContinue }
$dir = [string]$env:CHIMERALINK_DIR
if ($dir -and (Test-Path -LiteralPath $dir) -and -not (Get-ChildItem -LiteralPath $dir -Force)) {
	Remove-Item -LiteralPath $dir -Force -ErrorAction SilentlyContinue
}
`
