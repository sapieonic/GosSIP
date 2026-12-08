package rtp

// G.711 helpers: direct μ-law↔A-law conversion as tabulated in ITU-T G.711
// (Tables 3 and 4), and A-law/μ-law ↔ 16-bit linear PCM.
//
// Codes are the transmitted octets: A-law with its even bits inverted (silence
// is 0xD5), μ-law with all bits inverted (silence is 0xFF).

// The conversion tables in magnitude form: index and value are the 7-bit
// magnitude (0 = smallest) after removing the sign and the bit inversion.
// The sign carries over unchanged. Values are those of G.711 Tables 3 and 4.
var (
	ulawMagToALawMag = [128]uint8{
		0, 0, 1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7,
		8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23,
		24, 26, 28, 30, 32, 33, 34, 35, 36, 37, 38, 39, 40, 41, 42, 43,
		45, 47, 48, 49, 50, 51, 52, 53, 54, 55, 56, 57, 58, 59, 60, 61,
		63, 64, 65, 66, 67, 68, 69, 70, 71, 72, 73, 74, 75, 76, 77, 78,
		79, 81, 82, 83, 84, 85, 86, 87, 88, 89, 90, 91, 92, 93, 94, 95,
		96, 97, 98, 99, 100, 101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111,
		112, 113, 114, 115, 116, 117, 118, 119, 120, 121, 122, 123, 124, 125, 126, 127,
	}
	alawMagToULawMag = [128]uint8{
		1, 3, 5, 7, 9, 11, 13, 15, 16, 17, 18, 19, 20, 21, 22, 23,
		24, 25, 26, 27, 28, 29, 30, 31, 32, 32, 33, 33, 34, 34, 35, 35,
		36, 37, 38, 39, 40, 41, 42, 43, 44, 45, 46, 47, 48, 48, 49, 49,
		50, 51, 52, 53, 54, 55, 56, 57, 58, 59, 60, 61, 62, 63, 64, 64,
		65, 66, 67, 68, 69, 70, 71, 72, 73, 74, 75, 76, 77, 78, 79, 80,
		80, 81, 82, 83, 84, 85, 86, 87, 88, 89, 90, 91, 92, 93, 94, 95,
		96, 97, 98, 99, 100, 101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111,
		112, 113, 114, 115, 116, 117, 118, 119, 120, 121, 122, 123, 124, 125, 126, 127,
	}
)

// Full 256-entry lookup tables, derived once from the tables above and the
// decoders below. They are never written after package initialisation.
var (
	ulawToALaw   = buildULawToALaw()
	alawToULaw   = buildALawToULaw()
	alawToLinear = buildALawToLinear()
	ulawToLinear = buildULawToLinear()
)

func buildULawToALaw() (t [256]byte) {
	for u := range 256 {
		mag := ulawMagToALawMag[0x7F^(u&0x7F)]
		if u&0x80 != 0 { // positive
			t[u] = 0xD5 ^ mag
		} else {
			t[u] = 0x55 ^ mag
		}
	}
	return t
}

func buildALawToULaw() (t [256]byte) {
	for a := range 256 {
		if a&0x80 != 0 { // positive
			t[a] = 0xFF ^ alawMagToULawMag[(a^0xD5)&0x7F]
		} else {
			t[a] = 0x7F ^ alawMagToULawMag[(a^0x55)&0x7F]
		}
	}
	return t
}

func buildALawToLinear() (t [256]int16) {
	for a := range 256 {
		t[a] = decodeALaw(byte(a))
	}
	return t
}

func buildULawToLinear() (t [256]int16) {
	for u := range 256 {
		t[u] = decodeULaw(byte(u))
	}
	return t
}

// decodeALaw returns the G.711 reconstruction level of an A-law code,
// scaled to 16 bits (13-bit value shifted left by 3).
func decodeALaw(a byte) int16 {
	a ^= 0x55
	seg := (a >> 4) & 0x07
	mant := int32(a & 0x0F)
	var mag int32
	if seg == 0 {
		mag = mant<<4 + 8
	} else {
		mag = (mant<<4 + 0x108) << (seg - 1)
	}
	if a&0x80 != 0 {
		return int16(mag)
	}
	return int16(-mag)
}

// decodeULaw returns the G.711 reconstruction level of a μ-law code,
// scaled to 16 bits (14-bit value shifted left by 2).
func decodeULaw(u byte) int16 {
	u = ^u
	seg := (u >> 4) & 0x07
	mant := int32(u & 0x0F)
	mag := (mant<<3+0x84)<<seg - 0x84
	if u&0x80 != 0 {
		return int16(-mag)
	}
	return int16(mag)
}

// ULawToALaw converts μ-law codes to A-law codes (G.711 Table 3). dst and
// src may be the same slice; n = min(len(dst), len(src)) codes are converted.
func ULawToALaw(dst, src []byte) int {
	n := min(len(dst), len(src))
	dst, src = dst[:n], src[:n]
	for i, c := range src {
		dst[i] = ulawToALaw[c]
	}
	return n
}

// ALawToULaw converts A-law codes to μ-law codes (G.711 Table 4). dst and
// src may be the same slice; n = min(len(dst), len(src)) codes are converted.
func ALawToULaw(dst, src []byte) int {
	n := min(len(dst), len(src))
	dst, src = dst[:n], src[:n]
	for i, c := range src {
		dst[i] = alawToULaw[c]
	}
	return n
}

// ALawToPCM decodes A-law codes to 16-bit linear samples. It converts
// min(len(dst), len(src)) samples and returns that count.
func ALawToPCM(dst []int16, src []byte) int {
	n := min(len(dst), len(src))
	dst, src = dst[:n], src[:n]
	for i, c := range src {
		dst[i] = alawToLinear[c]
	}
	return n
}

// ULawToPCM decodes μ-law codes to 16-bit linear samples. It converts
// min(len(dst), len(src)) samples and returns that count.
func ULawToPCM(dst []int16, src []byte) int {
	n := min(len(dst), len(src))
	dst, src = dst[:n], src[:n]
	for i, c := range src {
		dst[i] = ulawToLinear[c]
	}
	return n
}

// ALawSample decodes one A-law code.
func ALawSample(a byte) int16 { return alawToLinear[a] }

// ULawSample decodes one μ-law code.
func ULawSample(u byte) int16 { return ulawToLinear[u] }

// EncodeALaw encodes a 16-bit linear sample as A-law (G.711 segment coding,
// truncating within the segment).
func EncodeALaw(s int16) byte {
	x := int32(s)
	mask := byte(0xD5)
	if x < 0 {
		mask = 0x55
		x = -x - 1
	}
	x >>= 3 // 13-bit magnitude
	var seg byte
	for seg = 0; seg < 8; seg++ {
		if x < 0x20<<seg {
			break
		}
	}
	if seg >= 8 {
		return 0x7F ^ mask
	}
	code := seg << 4
	if seg < 2 {
		code |= byte(x>>1) & 0x0F
	} else {
		code |= byte(x>>seg) & 0x0F
	}
	return code ^ mask
}

// EncodeULaw encodes a 16-bit linear sample as μ-law (G.711 segment coding
// with the standard bias).
func EncodeULaw(s int16) byte {
	const (
		bias = 0x84 >> 2
		clip = 8159
	)
	x := int32(s) >> 2 // 14-bit
	mask := byte(0xFF)
	if x < 0 {
		x = -x
		mask = 0x7F
	}
	x = min(x, clip) + bias
	var seg byte
	for seg = 0; seg < 8; seg++ {
		if x < 0x40<<seg {
			break
		}
	}
	if seg >= 8 {
		return 0x7F ^ mask
	}
	code := seg<<4 | byte(x>>(seg+1))&0x0F
	return code ^ mask
}
