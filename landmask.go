package main

import (
	"bytes"
	_ "embed"
	"image"
	"image/color"
	"image/png"
	"math"
)

// Land mask: where an asset can physically be. geodata/landmask.png covers
// exactly mapBounds (geo.go) at ~1 m per pixel: white = land, piers and
// pontoons (allowed), black = open water (no-go). It's built by
// tools/make_landmask.py from the City of Helsinki's official sea-area layer,
// with the piers/pontoons carved back out of it using the aerial photo.
//
// The robust position filter (robust.go) uses it to snap estimates that land
// in the water back onto the nearest pier or shore, and to drop ones that are
// far out to sea.

//go:embed geodata/landmask.png
var landmaskPNG []byte

type landMask struct {
	w, h         int
	cellW, cellH float64 // metres per cell
	land         []bool  // row-major, w*h
	// nearest[i] is the index of the land cell closest to cell i (i itself
	// for land cells), or -1 if there is no land at all.
	nearest []int32
}

var mask = mustLoadLandMask(landmaskPNG)

func mustLoadLandMask(b []byte) *landMask {
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		panic("landmask: " + err.Error())
	}
	return newLandMask(img)
}

func newLandMask(img image.Image) *landMask {
	r := img.Bounds()
	m := &landMask{w: r.Dx(), h: r.Dy()}
	m.cellW, m.cellH = mapWidthM/float64(m.w), mapHeightM/float64(m.h)
	m.land = make([]bool, m.w*m.h)
	for y := 0; y < m.h; y++ {
		for x := 0; x < m.w; x++ {
			g := color.GrayModel.Convert(img.At(r.Min.X+x, r.Min.Y+y)).(color.Gray)
			m.land[y*m.w+x] = g.Y >= 128
		}
	}
	m.computeNearest()
	return m
}

// computeNearest fills nearest with a multi-source breadth-first sweep out
// from every land cell, each water cell inheriting the closest (Euclidean)
// land cell among its neighbours' candidates. That's not guaranteed exact in
// every corner case, but is off by at most a cell or so: plenty for snapping
// a position estimate that's metres uncertain anyway.
func (m *landMask) computeNearest() {
	n := m.w * m.h
	m.nearest = make([]int32, n)
	queue := make([]int32, 0, n)
	for i := range m.nearest {
		if m.land[i] {
			m.nearest[i] = int32(i)
			queue = append(queue, int32(i))
		} else {
			m.nearest[i] = -1
		}
	}
	dist2 := func(a, b int32) int {
		ax, ay := int(a)%m.w, int(a)/m.w
		bx, by := int(b)%m.w, int(b)/m.w
		return (ax-bx)*(ax-bx) + (ay-by)*(ay-by)
	}
	for head := 0; head < len(queue); head++ {
		c := queue[head]
		src := m.nearest[c]
		cx, cy := int(c)%m.w, int(c)/m.w
		for dy := -1; dy <= 1; dy++ {
			for dx := -1; dx <= 1; dx++ {
				nx, ny := cx+dx, cy+dy
				if (dx == 0 && dy == 0) || nx < 0 || ny < 0 || nx >= m.w || ny >= m.h {
					continue
				}
				ni := int32(ny*m.w + nx)
				cur := m.nearest[ni]
				if cur == -1 {
					m.nearest[ni] = src
					queue = append(queue, ni)
				} else if !m.land[ni] && dist2(ni, src) < dist2(ni, cur) {
					m.nearest[ni] = src // improve, but it's already queued
				}
			}
		}
	}
}

// cell returns the mask cell holding map-metre point (x,y), clamped to the
// map edges.
func (m *landMask) cell(x, y float64) int {
	cx := int(math.Floor(x / m.cellW))
	cy := int(math.Floor(y / m.cellH))
	cx = min(max(cx, 0), m.w-1)
	cy = min(max(cy, 0), m.h-1)
	return cy*m.w + cx
}

// isLand reports whether an asset could be at (x,y). Points off the map are
// judged by the nearest map edge.
func (m *landMask) isLand(x, y float64) bool {
	return m.land[m.cell(x, y)]
}

// snapToLand returns (x,y) unchanged if it's on land; otherwise the centre of
// the nearest land cell and how far away that is, in metres. ok is false only
// if the mask has no land at all.
func (m *landMask) snapToLand(x, y float64) (sx, sy, distM float64, ok bool) {
	i := m.cell(x, y)
	if m.land[i] {
		return x, y, 0, true
	}
	j := m.nearest[i]
	if j < 0 {
		return x, y, 0, false
	}
	sx = (float64(int(j)%m.w) + 0.5) * m.cellW
	sy = (float64(int(j)/m.w) + 0.5) * m.cellH
	return sx, sy, math.Hypot(sx-x, sy-y), true
}
