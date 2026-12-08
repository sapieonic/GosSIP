package simtrunk

import "math"

// G.711 encoders (ITU-T G.711 segment search), written for the tone
// generator. The trunk never decodes audio.

var (
	alawSegEnd = [8]int{0x1F, 0x3F, 0x7F, 0xFF, 0x1FF, 0x3FF, 0x7FF, 0xFFF}
	ulawSegEnd = [8]int{0x3F, 0x7F, 0xFF, 0x1FF, 0x3FF, 0x7FF, 0xFFF, 0x1FFF}
)

func segment(v int, ends *[8]int) int {
	for i, e := range ends {
		if v <= e {
			return i
		}
	}
	return 8
}

// encodeALaw encodes one 16-bit linear sample.
func encodeALaw(s int16) byte {
	pcm := int(s) >> 3
	mask := 0xD5
	if pcm < 0 {
		mask = 0x55
		pcm = -pcm - 1
	}
	seg := segment(pcm, &alawSegEnd)
	if seg >= 8 {
		return byte(0x7F ^ mask)
	}
	v := seg << 4
	if seg < 2 {
		v |= (pcm >> 1) & 0x0F
	} else {
		v |= (pcm >> seg) & 0x0F
	}
	return byte(v ^ mask)
}

// encodeULaw encodes one 16-bit linear sample.
func encodeULaw(s int16) byte {
	const clip = 8159
	pcm := int(s) >> 2
	mask := 0xFF
	if pcm < 0 {
		pcm = -pcm
		mask = 0x7F
	}
	if pcm > clip {
		pcm = clip
	}
	pcm += 0x21
	seg := segment(pcm, &ulawSegEnd)
	if seg >= 8 {
		return byte(0x7F ^ mask)
	}
	v := (seg << 4) | ((pcm >> (seg + 1)) & 0x0F)
	return byte(v ^ mask)
}

// toneGen produces 20 ms frames of a sine tone, phase-continuous.
type toneGen struct {
	hz    float64
	phase float64
	pt    uint8
}

func (g *toneGen) frame() []byte {
	out := make([]byte, 160)
	step := 2 * math.Pi * g.hz / 8000
	for i := range out {
		s := int16(8000 * math.Sin(g.phase))
		g.phase += step
		if g.pt == ptPCMU {
			out[i] = encodeULaw(s)
		} else {
			out[i] = encodeALaw(s)
		}
	}
	g.phase = math.Mod(g.phase, 2*math.Pi)
	return out
}
