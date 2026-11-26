# Requires PowerShell 7, Windows desktop, WebView2 and the Go toolchain.
# Run from the FileES root. Builds and runs test processes only.
param([string]$Go='go',[switch]$OrbitControl,[string]$OrbitVariants='',[switch]$OrbitLive)
$ErrorActionPreference='Stop'
$root=(Resolve-Path .).Path
if(!(Test-Path -LiteralPath 'cmd/filees-gui-wails/snapshot_delivery.go')){throw 'Run from the FileES repository'}
$dir=(New-Item -ItemType Directory -Path (Join-Path $root ('tmp/wails-ab-'+[guid]::NewGuid().ToString('N')))).FullName
$target=(Resolve-Path tools/desktop-memory-analysis/wails-ab.go.in).Path
$insert=Join-Path $root 'cmd/filees-gui-wails/ab_dashboard_windows_test.go'
if(Test-Path -LiteralPath $insert){throw 'Existing test would be shadowed'}
$overlay=Join-Path $dir 'overlay.json'
@{Replace=@{$insert=$target}}|ConvertTo-Json|Out-File -Encoding utf8NoBOM $overlay
Copy-Item -LiteralPath go.mod -Destination "$dir/stable.mod"
Copy-Item -LiteralPath go.sum -Destination "$dir/stable.sum"
Write-Host "Fixture and outputs: $dir"
foreach($v in 'stable','beta'){
 if($v -eq 'beta'){
  Copy-Item -LiteralPath "$dir/stable.mod" -Destination "$dir/beta.mod"
  Copy-Item -LiteralPath "$dir/stable.sum" -Destination "$dir/beta.sum"
 }
 $tag=if($v -eq 'stable'){'v3.1.0'}else{'v3.0.0-beta.6'}
 & $Go mod edit "-modfile=$dir/$v.mod" "-require=github.com/wailsapp/wails/v3@$tag"
 if($LASTEXITCODE){throw 'mod edit failed'}
 & $Go test -c -mod=mod "-modfile=$dir/$v.mod" "-overlay=$overlay" -tags production -o "$dir/$v.test.exe" ./cmd/filees-gui-wails
 if($LASTEXITCODE){throw "build failed: $v"}
}
[string[]]$cases=if($OrbitVariants -or $OrbitLive){'beta'}elseif($OrbitControl){'stable'}else{'beta','stable','stable','beta'}
for($i=0;$i -lt $cases.Count;$i++){
 $v=$cases[$i];$d=(New-Item -ItemType Directory -Path "$dir/$i-$v").FullName
 $pi=[Diagnostics.ProcessStartInfo]::new("$dir/$v.test.exe")
 $pi.UseShellExecute=$false;$pi.CreateNoWindow=$true;$pi.WorkingDirectory=$d
 $pi.Arguments='-test.run=^TestIsolatedDashboardAB$ -test.v -test.timeout=35m'
 $pi.Environment['FILEES_AB_ORBIT_LIVE']=if($OrbitLive){'1'}else{'0'}
 $pi.Environment['FILEES_AB_ORBIT_VARIANTS']=$OrbitVariants
 $pi.Environment['FILEES_AB_RUN']='1'
 $pi.Environment['FILEES_AB_PROFILE']="$d/profile"
 $pi.Environment['WEBVIEW2_USER_DATA_FOLDER']="$d/profile"
 $pi.Environment['FILEES_AB_ORBIT_CONTROL']=if($OrbitControl){'1'}else{'0'}
 $pi.RedirectStandardOutput=$true;$pi.RedirectStandardError=$true
 $p=[Diagnostics.Process]::Start($pi)
 $out=$p.StandardOutput.ReadToEndAsync();$err=$p.StandardError.ReadToEndAsync()
 $p.WaitForExit();$out.Result|Out-File "$d/out.log";$err.Result|Out-File "$d/err.log"
 $out.Result
 if($p.ExitCode -ne 0){throw "Fixture failed: $d"}
}
