package mediasig

import (
	"math"
	"math/bits"
	"slices"
)

const (
	// GridSize is the edge of the square grayscale frame decoded for hashing.
	// Frames are stretched to a square; trimming black bars afterwards maps
	// letterboxed and full-frame versions of a picture onto the same region.
	GridSize   = 128
	frameBytes = GridSize * GridSize

	// dctSize is the edge of the content image fed to the DCT. The hash keeps
	// the 8×8 lowest frequencies after the DC row and column.
	dctSize  = 32
	hashEdge = 8

	// A bar row or column is dark and flat. Bars are only trimmed from the
	// edges, at most maxBarLines (30% of the grid) from each.
	barMaxMean   = 32.0
	barMaxStdDev = 10.0
	maxBarLines  = GridSize * 3 / 10

	// informativeMinStdDev rejects black, faded and flat frames, which match
	// one another regardless of the video they come from.
	informativeMinStdDev = 6.0
)

// Distance returns the number of differing bits between two frame hashes.
func Distance(a, b uint64) int {
	return bits.OnesCount64(a ^ b)
}

// HashFrame returns the perceptual hash of a GridSize×GridSize grayscale frame
// and whether the frame is informative. Black bars are trimmed first so that
// letterboxed, pillarboxed and full-frame versions hash alike.
func HashFrame(gray []byte) (uint64, bool) {
	if len(gray) != frameBytes {
		return 0, false
	}
	region := contentRegion(gray)
	if regionStdDev(gray, region) < informativeMinStdDev {
		return 0, false
	}
	var pixels [dctSize][dctSize]float64
	resizeRegion(gray, region, &pixels)
	return phash(&pixels), true
}

type rect struct{ x0, y0, x1, y1 int }

func (r rect) width() int  { return r.x1 - r.x0 }
func (r rect) height() int { return r.y1 - r.y0 }

func contentRegion(gray []byte) rect {
	r := rect{0, 0, GridSize, GridSize}
	for r.y0 < maxBarLines && isBar(gray, rect{r.x0, r.y0, r.x1, r.y0 + 1}) {
		r.y0++
	}
	for GridSize-r.y1 < maxBarLines && isBar(gray, rect{r.x0, r.y1 - 1, r.x1, r.y1}) {
		r.y1--
	}
	for r.x0 < maxBarLines && isBar(gray, rect{r.x0, r.y0, r.x0 + 1, r.y1}) {
		r.x0++
	}
	for GridSize-r.x1 < maxBarLines && isBar(gray, rect{r.x1 - 1, r.y0, r.x1, r.y1}) {
		r.x1--
	}
	return r
}

func isBar(gray []byte, r rect) bool {
	mean, stdDev := regionStats(gray, r)
	return mean <= barMaxMean && stdDev <= barMaxStdDev
}

func regionStdDev(gray []byte, r rect) float64 {
	_, stdDev := regionStats(gray, r)
	return stdDev
}

func regionStats(gray []byte, r rect) (mean, stdDev float64) {
	w := r.width()
	h := r.height()
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	n := float64(w * h)
	var sum, sumSquares uint64
	if w == 1 {
		idx := r.y0*GridSize + r.x0
		for y := r.y0; y < r.y1; y++ {
			u := uint64(gray[idx])
			sum += u
			sumSquares += u * u
			idx += GridSize
		}
	} else {
		var s0, s1, s2, s3 uint64
		var q0, q1, q2, q3 uint64
		for y := r.y0; y < r.y1; y++ {
			row := gray[y*GridSize+r.x0 : y*GridSize+r.x1]
			i := 0
			for ; i+3 < len(row); i += 4 {
				v0 := uint64(row[i])
				v1 := uint64(row[i+1])
				v2 := uint64(row[i+2])
				v3 := uint64(row[i+3])
				s0 += v0
				s1 += v1
				s2 += v2
				s3 += v3
				q0 += v0 * v0
				q1 += v1 * v1
				q2 += v2 * v2
				q3 += v3 * v3
			}
			for ; i < len(row); i++ {
				v := uint64(row[i])
				s0 += v
				q0 += v * v
			}
		}
		sum = s0 + s1 + s2 + s3
		sumSquares = q0 + q1 + q2 + q3
	}
	mean = float64(sum) / n
	variance := float64(sumSquares)/n - mean*mean
	return mean, math.Sqrt(math.Max(0, variance))
}

// resizeRegion box-averages the region onto a dctSize×dctSize grid. Trimming
// keeps at least 40% of each dimension, so every cell covers a source pixel.
func resizeRegion(gray []byte, r rect, out *[dctSize][dctSize]float64) {
	rw := r.width()
	rh := r.height()
	// Fast path for untrimmed 128×128 frames: every cell is an exact 4×4 block,
	// and dividing by 16 is exact in IEEE-754 float64 (* 0.0625).
	if r.x0 == 0 && r.y0 == 0 && rw == GridSize && rh == GridSize && len(gray) >= frameBytes {
		const inv16 = 1.0 / 16.0
		_ = gray[frameBytes-1]
		for cy := 0; cy < dctSize; cy++ {
			yBase := cy * 4 * GridSize
			r0 := gray[yBase : yBase+GridSize]
			r1 := gray[yBase+GridSize : yBase+2*GridSize]
			r2 := gray[yBase+2*GridSize : yBase+3*GridSize]
			r3 := gray[yBase+3*GridSize : yBase+4*GridSize]
			dst := &out[cy]
			for cx := 0; cx < dctSize; cx++ {
				x := cx * 4
				sum := uint32(r0[x]) + uint32(r0[x+1]) + uint32(r0[x+2]) + uint32(r0[x+3]) +
					uint32(r1[x]) + uint32(r1[x+1]) + uint32(r1[x+2]) + uint32(r1[x+3]) +
					uint32(r2[x]) + uint32(r2[x+1]) + uint32(r2[x+2]) + uint32(r2[x+3]) +
					uint32(r3[x]) + uint32(r3[x+1]) + uint32(r3[x+2]) + uint32(r3[x+3])
				dst[cx] = float64(sum) * inv16
			}
		}
		return
	}
	var xs [dctSize][2]int
	for cx := 0; cx < dctSize; cx++ {
		x0 := r.x0 + cx*rw/dctSize
		x1 := max(x0+1, r.x0+(cx+1)*rw/dctSize)
		xs[cx] = [2]int{x0, x1}
	}
	for cy := 0; cy < dctSize; cy++ {
		y0 := r.y0 + cy*rh/dctSize
		y1 := max(y0+1, r.y0+(cy+1)*rh/dctSize)
		dy := y1 - y0
		dst := &out[cy]
		for cx := 0; cx < dctSize; cx++ {
			x0, x1 := xs[cx][0], xs[cx][1]
			var sum uint64
			for y := y0; y < y1; y++ {
				for _, v := range gray[y*GridSize+x0 : y*GridSize+x1] {
					sum += uint64(v)
				}
			}
			dst[cx] = float64(sum) / float64(dy*(x1-x0))
		}
	}
}

var dctCos = func() [hashEdge + 1][dctSize]float64 {
	var table [hashEdge + 1][dctSize]float64
	for u := range table {
		for x := range dctSize {
			table[u][x] = math.Cos(float64(2*x+1) * float64(u) * math.Pi / (2 * dctSize))
		}
	}
	return table
}()

var dctCosT = func() [dctSize][hashEdge]float64 {
	var table [dctSize][hashEdge]float64
	for x := range dctSize {
		for v := range hashEdge {
			table[x][v] = dctCos[v+1][x]
		}
	}
	return table
}()

// phash sets one bit per low-frequency DCT coefficient above their median.
// The DC row and column are excluded: they encode brightness, not structure.
func phash(pixels *[dctSize][dctSize]float64) uint64 {
	// Separable DCT restricted to the frequencies the hash keeps.
	var rows [dctSize][hashEdge]float64
	for y := range dctSize {
		line := &pixels[y]
		var s0, s1, s2, s3, s4, s5, s6, s7 float64
		for x := range dctSize {
			p := line[x]
			c := &dctCosT[x]
			s0 += p * c[0]
			s1 += p * c[1]
			s2 += p * c[2]
			s3 += p * c[3]
			s4 += p * c[4]
			s5 += p * c[5]
			s6 += p * c[6]
			s7 += p * c[7]
		}
		rows[y] = [hashEdge]float64{s0, s1, s2, s3, s4, s5, s6, s7}
	}
	var coefficients [hashEdge * hashEdge]float64
	for u := 1; u <= hashEdge; u++ {
		cu := &dctCos[u]
		var s0, s1, s2, s3, s4, s5, s6, s7 float64
		for y := range dctSize {
			c := cu[y]
			r := &rows[y]
			s0 += r[0] * c
			s1 += r[1] * c
			s2 += r[2] * c
			s3 += r[3] * c
			s4 += r[4] * c
			s5 += r[5] * c
			s6 += r[6] * c
			s7 += r[7] * c
		}
		base := (u - 1) * hashEdge
		coefficients[base+0] = s0
		coefficients[base+1] = s1
		coefficients[base+2] = s2
		coefficients[base+3] = s3
		coefficients[base+4] = s4
		coefficients[base+5] = s5
		coefficients[base+6] = s6
		coefficients[base+7] = s7
	}
	sorted := coefficients
	slices.Sort(sorted[:])
	median := (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
	var hash uint64
	for i, c := range coefficients {
		if c > median {
			hash |= 1 << uint(i)
		}
	}
	return hash
}
