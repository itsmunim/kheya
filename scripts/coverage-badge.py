#!/usr/bin/env python3
"""Generate a local SVG coverage badge from a percentage string."""

import sys
from pathlib import Path

if len(sys.argv) != 3:
    raise SystemExit("usage: coverage-badge.py <percent> <output.svg>")

raw = sys.argv[1].strip().rstrip("%")
try:
    pct = float(raw)
except ValueError:
    raise SystemExit(f"invalid coverage percentage: {raw!r}")
pct = max(0.0, min(100.0, pct))
label = "coverage"
value = f"{pct:.1f}%"

if pct >= 90:
    color = "#4c1"
elif pct >= 80:
    color = "#dfb317"
elif pct >= 70:
    color = "#fe7d37"
else:
    color = "#e05d44"

left, right = 68, 44
width = left + right
left_center = left / 2
right_center = left + right / 2
svg = f'''<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="20" role="img" aria-label="{label}: {value}">
  <title>{label}: {value}</title>
  <linearGradient id="s" x2="0" y2="100%">
    <stop offset="0" stop-color="#bbb" stop-opacity=".1"/>
    <stop offset="1" stop-opacity=".1"/>
  </linearGradient>
  <clipPath id="r"><rect width="{width}" height="20" rx="3" fill="#fff"/></clipPath>
  <g clip-path="url(#r)">
    <rect width="{left}" height="20" fill="#555"/>
    <rect x="{left}" width="{right}" height="20" fill="{color}"/>
    <rect width="{width}" height="20" fill="url(#s)"/>
  </g>
  <g fill="#fff" text-anchor="middle" font-family="Verdana,Geneva,DejaVu Sans,sans-serif" text-rendering="geometricPrecision" font-size="110">
    <text x="{left_center * 10:.0f}" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="{(left - 12) * 10:.0f}" lengthAdjust="spacing">{label}</text>
    <text x="{left_center * 10:.0f}" y="140" transform="scale(.1)" textLength="{(left - 12) * 10:.0f}" lengthAdjust="spacing">{label}</text>
    <text x="{right_center * 10:.0f}" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="{(right - 12) * 10:.0f}" lengthAdjust="spacing">{value}</text>
    <text x="{right_center * 10:.0f}" y="140" transform="scale(.1)" textLength="{(right - 12) * 10:.0f}" lengthAdjust="spacing">{value}</text>
  </g>
</svg>
'''
Path(sys.argv[2]).write_text(svg)
