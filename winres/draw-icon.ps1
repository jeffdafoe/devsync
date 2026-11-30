# Draws the devsync icon at each size, so small sizes stay sharp instead of
# being scaled down from 256 px, and packs them into devsync.ico.
# After a change, rebuild the resource object (see README).
Add-Type -AssemblyName System.Drawing

function Draw-Icon([int]$s, [string]$file) {
    $bmp = New-Object System.Drawing.Bitmap($s, $s)
    $g = [System.Drawing.Graphics]::FromImage($bmp)
    $g.SmoothingMode = [System.Drawing.Drawing2D.SmoothingMode]::AntiAlias
    $g.PixelOffsetMode = [System.Drawing.Drawing2D.PixelOffsetMode]::HighQuality
    $g.Clear([System.Drawing.Color]::Transparent)

    # Rounded square with a top-to-bottom blue gradient.
    $inset = [Math]::Max(0.5, $s * 0.03)
    $size = $s - 2 * $inset
    $r = $size * 0.22
    $bg = New-Object System.Drawing.Drawing2D.GraphicsPath
    $bg.AddArc($inset, $inset, 2 * $r, 2 * $r, 180, 90)
    $bg.AddArc($inset + $size - 2 * $r, $inset, 2 * $r, 2 * $r, 270, 90)
    $bg.AddArc($inset + $size - 2 * $r, $inset + $size - 2 * $r, 2 * $r, 2 * $r, 0, 90)
    $bg.AddArc($inset, $inset + $size - 2 * $r, 2 * $r, 2 * $r, 90, 90)
    $bg.CloseFigure()
    $rect = New-Object System.Drawing.RectangleF(0, 0, $s, $s)
    $top = [System.Drawing.Color]::FromArgb(255, 0x4a, 0x8a, 0xf4)
    $bottom = [System.Drawing.Color]::FromArgb(255, 0x1f, 0x52, 0xc0)
    $brush = New-Object System.Drawing.Drawing2D.LinearGradientBrush($rect, $top, $bottom, 90.0)
    $g.FillPath($brush, $bg)

    # Upload arrow over a base bar.
    $white = New-Object System.Drawing.SolidBrush([System.Drawing.Color]::White)
    $pts = @(
        (New-Object System.Drawing.PointF(($s * 0.50), ($s * 0.17))),
        (New-Object System.Drawing.PointF(($s * 0.80), ($s * 0.47))),
        (New-Object System.Drawing.PointF(($s * 0.60), ($s * 0.47))),
        (New-Object System.Drawing.PointF(($s * 0.60), ($s * 0.69))),
        (New-Object System.Drawing.PointF(($s * 0.40), ($s * 0.69))),
        (New-Object System.Drawing.PointF(($s * 0.40), ($s * 0.47))),
        (New-Object System.Drawing.PointF(($s * 0.20), ($s * 0.47)))
    )
    $g.FillPolygon($white, $pts)
    $g.FillRectangle($white, ($s * 0.20), ($s * 0.76), ($s * 0.60), [Math]::Max(1.5, $s * 0.09))

    $g.Dispose()
    $bmp.Save($file, [System.Drawing.Imaging.ImageFormat]::Png)
    $bmp.Dispose()
}

$sizes = 16, 32, 48, 256
foreach ($s in $sizes) {
    Draw-Icon $s (Join-Path $PSScriptRoot "icon$s.png")
}

# ICO file: a 6-byte header, one 16-byte entry per image, then the PNG data.
# Windows Vista and later read PNG images inside an ICO at any size.
$images = foreach ($s in $sizes) { ,[System.IO.File]::ReadAllBytes((Join-Path $PSScriptRoot "icon$s.png")) }
$ms = New-Object System.IO.MemoryStream
$w = New-Object System.IO.BinaryWriter($ms)
$w.Write([UInt16]0)
$w.Write([UInt16]1)
$w.Write([UInt16]$sizes.Count)
$offset = 6 + 16 * $sizes.Count
for ($i = 0; $i -lt $sizes.Count; $i++) {
    $dim = $sizes[$i]
    if ($dim -ge 256) {
        $dim = 0
    }
    $w.Write([Byte]$dim)
    $w.Write([Byte]$dim)
    $w.Write([Byte]0)
    $w.Write([Byte]0)
    $w.Write([UInt16]1)
    $w.Write([UInt16]32)
    $w.Write([UInt32]$images[$i].Length)
    $w.Write([UInt32]$offset)
    $offset += $images[$i].Length
}
foreach ($img in $images) {
    $w.Write($img)
}
$w.Flush()
[System.IO.File]::WriteAllBytes((Join-Path $PSScriptRoot "devsync.ico"), $ms.ToArray())
$w.Dispose()
