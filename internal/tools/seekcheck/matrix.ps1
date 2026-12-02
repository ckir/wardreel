# Runs seekcheck on each file in each installed browser, one at a time, each
# browser in a throwaway profile so the user's own sessions are untouched.
# Windows only. $Dir holds <file>.mp4 for every name in -Files, and the logs
# are written there as log-<file>-<browser>.txt. $Exe is a seekcheck binary.
# Run browsers one after another, never several at once: each run starts a
# full browser, and parallel runs have exhausted memory on a 16 GB machine.
param(
  [Parameter(Mandatory)][string]$Dir,
  [Parameter(Mandatory)][string]$Exe,
  [string[]]$Files = @('coded60-control', 'coded60-emptystss', 'coded60-elst2'),
  [string]$Seconds = '60',
  [string]$Fps = '10',
  [string]$First = '',
  [string[]]$Only = @('chrome', 'firefox', 'edge')
)

$url = 'http://127.0.0.1:8711/'
$browsers = @{
  chrome  = 'C:\Program Files\Google\Chrome\Application\chrome.exe'
  firefox = 'C:\Program Files\Mozilla Firefox\firefox.exe'
  edge    = 'C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe'
  opera   = "$env:LOCALAPPDATA\Programs\Opera Neon\opera.exe"
}

function Stop-ByCommandLine([string]$needle) {
  Get-CimInstance Win32_Process |
    Where-Object { $_.CommandLine -and $_.CommandLine.Contains($needle) } |
    ForEach-Object { try { Stop-Process -Id $_.ProcessId -Force -ErrorAction Stop } catch {} }
}

if (-not (Test-Path -PathType Leaf $Exe)) { throw "seekcheck binary not found: $Exe" }

# One attempt. Returns 'result', 'no-contact' (the browser never asked the
# server for anything, which is a launch problem and not a finding),
# 'server-exited' (seekcheck stopped before a result: a busy port or a file
# it could not read; see the .err log) or 'no-result' (the page loaded but
# never reported).
function Invoke-Run([string]$f, [string]$b, [int]$attempt) {
  $log  = Join-Path $Dir "log-$f-$b.txt"
  $prof = Join-Path $Dir "prof-$b-$f-$attempt"
  Remove-Item -Force $log, "$log.err" -ErrorAction SilentlyContinue
  Remove-Item -Recurse -Force $prof -ErrorAction SilentlyContinue
  New-Item -ItemType Directory -Force $prof | Out-Null

  if ($b -eq 'firefox') {
    # Keep a new profile from opening welcome pages or prompts over the test.
    @'
user_pref("browser.shell.checkDefaultBrowser", false);
user_pref("browser.aboutwelcome.enabled", false);
user_pref("datareporting.policy.dataSubmissionEnabled", false);
user_pref("toolkit.telemetry.reportingpolicy.firstRun", false);
user_pref("browser.startup.homepage_override.mstone", "ignore");
user_pref("startup.homepage_welcome_url", "");
user_pref("startup.homepage_welcome_url.additional", "");
// Like Chrome, Firefox throttles a window it thinks is hidden: timers fire
// late and video loads slowly. These keep the test window running at speed.
user_pref("widget.windows.window_occlusion_tracking.enabled", false);
user_pref("dom.min_background_timeout_value", 4);
user_pref("dom.timeout.enable_budget_timer_throttling", false);
user_pref("media.suspend-bkgnd-video.enabled", false);
user_pref("media.block-autoplay-until-in-foreground", false);
'@ | Set-Content -Encoding ascii (Join-Path $prof 'user.js')
    $browserArgs = @('-no-remote', '-profile', $prof, '-new-window', $url)
  } else {
    $browserArgs = @("--user-data-dir=$prof", '--no-first-run', '--no-default-browser-check', '--disable-backgrounding-occluded-windows', '--disable-renderer-backgrounding', '--disable-background-media-suspend', '--new-window', $url)
  }

  $srv = Start-Process -FilePath $Exe `
    -ArgumentList (@((Join-Path $Dir "$f.mp4"), $Seconds, $Fps) + $(if ($First) { @($First) } else { @() })) `
    -RedirectStandardOutput $log -RedirectStandardError "$log.err" -PassThru -WindowStyle Hidden
  Start-Sleep -Milliseconds 1000
  Start-Process -FilePath $browsers[$b] -ArgumentList $browserArgs | Out-Null

  $started  = Get-Date
  $outcome  = 'no-result'
  while (((Get-Date) - $started).TotalSeconds -lt 120) {
    Start-Sleep -Milliseconds 500
    if (Select-String -Path $log -Pattern '^PAGE result:' -Quiet) { $outcome = 'result'; break }
    if ($srv.HasExited) { $outcome = 'server-exited'; break }
    $contact = Select-String -Path $log -Pattern '^(VIDEO|PAGE) ' -Quiet
    if (-not $contact -and ((Get-Date) - $started).TotalSeconds -gt 30) { $outcome = 'no-contact'; break }
  }
  # Let any response still in flight finish, so the log is complete.
  Start-Sleep -Milliseconds 1500

  Stop-ByCommandLine $prof
  try { Stop-Process -Id $srv.Id -Force -ErrorAction Stop } catch {}
  Start-Sleep -Milliseconds 800
  Remove-Item -Recurse -Force $prof -ErrorAction SilentlyContinue
  return $outcome
}

foreach ($f in $Files) {
  if (-not (Test-Path -PathType Leaf (Join-Path $Dir "$f.mp4"))) {
    "{0,-13} missing: {1}" -f $f, (Join-Path $Dir "$f.mp4")
    continue
  }
  foreach ($b in $Only) {
    if (-not $browsers.ContainsKey($b) -or -not (Test-Path -PathType Leaf $browsers[$b])) {
      "{0,-13} {1,-8} browser not installed: {2}" -f $f, $b, $browsers[$b]
      continue
    }
    $outcome = 'no-contact'
    for ($attempt = 1; $attempt -le 3 -and $outcome -eq 'no-contact'; $attempt++) {
      $outcome = Invoke-Run $f $b $attempt
      "{0,-13} {1,-8} attempt {2}: {3}" -f $f, $b, $attempt, $outcome
    }
  }
}
'ALL RUNS FINISHED'
