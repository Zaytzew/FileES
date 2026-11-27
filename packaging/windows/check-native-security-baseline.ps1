# Packaging gate for the reviewed Windows x64 SVN stack; not a CVE scanner.
# A change of major/minor line requires a new review, not a numeric ">=".
param([Parameter(Mandatory=$true)][string]$RuntimeDir)
$ErrorActionPreference = 'Stop'
$dir = (Resolve-Path -LiteralPath $RuntimeDir).Path
$baseline = [ordered]@{
    'libcrypto-3-x64.dll' = [version]'3.5.9.0'
    'libssl-3-x64.dll' = [version]'3.5.9.0'
    'libaprutil-1.dll' = [version]'1.6.6.0'
    'libexpat.dll' = [version]'2.11.0.0'
    'libz.dll' = [version]'1.4.0.0'
    'sqlite3.dll' = [version]'3.54.1.0'
}
if (Test-Path -LiteralPath (Join-Path $dir 'z.dll')) { throw 'Unexpected legacy zlib in Windows SVN payload' }
foreach ($name in $baseline.Keys) {
    $item = Get-Item -LiteralPath (Join-Path $dir $name) -ErrorAction Stop
    $v = $item.VersionInfo
    $version = [version]::new($v.FileMajorPart, $v.FileMinorPart, $v.FileBuildPart, $v.FilePrivatePart)
    $min = $baseline[$name]
    if ($version.Major -ne $min.Major -or $version.Minor -ne $min.Minor -or $version -lt $min) {
        throw "Unreviewed Windows SVN dependency: $name $version; reviewed line starts at $min"
    }
}
