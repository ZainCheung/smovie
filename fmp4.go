package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
)

// fmp4Track holds the parsed metadata and sample table of a single video or
// audio track from a standard ISO BMFF MP4 file so it can be remuxed losslessly
// into fragmented MP4 (fMP4) for Media Source Extensions (MSE).
type fmp4Track struct {
	id         uint32
	handler    string // "vide" or "soun"
	timescale  uint32
	duration   uint64
	codec      string // RFC 6381 codec string, e.g. hvc1.1.6.L120.90 / mp4a.40.2
	tkhd       []byte
	edts       []byte
	mdhd       []byte
	hdlr       []byte
	mediaHdr   []byte // vmhd or smhd
	dinf       []byte
	stsd       []byte
	hasCTTS    bool
	signedCTTS bool
	samples    []fmp4Sample
}

type fmp4Sample struct {
	off      int64
	size     uint32
	dts      uint64
	duration uint32
	cto      int32
	sync     bool
}

type fmp4Plan struct {
	mvhd          []byte
	movieTimescal uint32
	movieDuration uint64
	tracks        []*fmp4Track
	mime          string
	initSeg       []byte
	fragments     []fmp4Fragment
}

type fmp4Fragment struct {
	seq      uint32
	slices   []fmp4TrackSlice // non-empty slices in track order
	maxEnd   int64            // highest byte offset+size needed in source mp4
	mdatSize uint64
}

type fmp4TrackSlice struct {
	track *fmp4Track
	start int // inclusive index into track.samples
	end   int // exclusive index into track.samples
}

type rawBox struct {
	typ              string
	start, body, end int
}

func scanBoxes(b []byte, from, to int) ([]rawBox, error) {
	var out []rawBox
	for at := from; at < to; {
		if to-at < 8 {
			return nil, errors.New("short mp4 box")
		}
		size := int(binary.BigEndian.Uint32(b[at:]))
		hdr := 8
		if size == 1 {
			if to-at < 16 {
				return nil, errors.New("short extended mp4 box")
			}
			size64 := binary.BigEndian.Uint64(b[at+8:])
			if size64 > uint64(to-at) {
				return nil, errors.New("mp4 box exceeds bounds")
			}
			size = int(size64)
			hdr = 16
		} else if size == 0 {
			size = to - at
		}
		if size < hdr || size > to-at {
			return nil, errors.New("invalid mp4 box size")
		}
		out = append(out, rawBox{
			typ:   string(b[at+4 : at+8]),
			start: at,
			body:  at + hdr,
			end:   at + size,
		})
		at += size
	}
	return out, nil
}

func findBox(b []byte, from, to int, typ string) (rawBox, bool) {
	boxes, err := scanBoxes(b, from, to)
	if err != nil {
		return rawBox{}, false
	}
	for _, bx := range boxes {
		if bx.typ == typ {
			return bx, true
		}
	}
	return rawBox{}, false
}

func writeBoxHeader(dst *bytes.Buffer, typ string, bodyLen int) {
	var h [8]byte
	binary.BigEndian.PutUint32(h[0:4], uint32(8+bodyLen))
	copy(h[4:8], typ)
	dst.Write(h[:])
}

func wrapBox(typ string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], body)
	return out
}

func wrapBoxes(typ string, children ...[]byte) []byte {
	n := 0
	for _, c := range children {
		n += len(c)
	}
	out := make([]byte, 8+n)
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	at := 8
	for _, c := range children {
		copy(out[at:], c)
		at += len(c)
	}
	return out
}

// readMoovFromReader locates and reads the moov box from an MP4 file.
// When waitReady is non-nil (streaming growing file), it waits until the bytes
// up to the needed offset are written or ctx is cancelled.
func readMoovFromFile(ctx context.Context, f *os.File, totalSize int64, waitReady func(ctx context.Context, need int64) error) ([]byte, error) {
	const maxMoovSize = 32 << 20
	var hdr [16]byte
	for at := int64(0); at < totalSize; {
		if waitReady != nil {
			if err := waitReady(ctx, min(at+16, totalSize)); err != nil {
				return nil, err
			}
		}
		if _, err := f.ReadAt(hdr[:8], at); err != nil {
			return nil, err
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		boxHdr := int64(8)
		if size == 1 {
			if at+16 > totalSize {
				return nil, errors.New("truncated 64-bit box header")
			}
			if _, err := f.ReadAt(hdr[8:16], at+8); err != nil {
				return nil, err
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			boxHdr = 16
		} else if size == 0 {
			size = totalSize - at
		}
		if size < boxHdr || at+size > totalSize {
			return nil, errors.New("corrupt top-level mp4 box")
		}
		if typ == "moov" {
			if size > maxMoovSize {
				return nil, errors.New("moov box too large")
			}
			if waitReady != nil {
				if err := waitReady(ctx, at+size); err != nil {
					return nil, err
				}
			}
			moov := make([]byte, size)
			if _, err := f.ReadAt(moov, at); err != nil {
				return nil, err
			}
			return moov, nil
		}
		if typ == "moof" {
			return nil, errors.New("already fragmented mp4")
		}
		at += size
	}
	return nil, errors.New("moov box not found")
}

// buildFMP4Plan parses a standard MP4's moov box and plans its init segment
// and keyframe-aligned media fragments.
func buildFMP4Plan(moov []byte, fileSize int64) (*fmp4Plan, error) {
	if len(moov) < 8 || string(moov[4:8]) != "moov" {
		return nil, errors.New("expected moov box")
	}
	moovHdr := 8
	if binary.BigEndian.Uint32(moov[0:4]) == 1 {
		moovHdr = 16
	}
	kids, err := scanBoxes(moov, moovHdr, len(moov))
	if err != nil {
		return nil, err
	}
	plan := &fmp4Plan{}
	for _, k := range kids {
		switch k.typ {
		case "mvex":
			return nil, errors.New("already fragmented mp4")
		case "mvhd":
			ts, dur, err := parseMVHD(moov[k.body:k.end])
			if err != nil {
				return nil, err
			}
			plan.mvhd = append([]byte(nil), moov[k.start:k.end]...)
			plan.movieTimescal = ts
			plan.movieDuration = dur
		case "trak":
			tr, err := parseFMP4Track(moov, k, fileSize)
			if err != nil {
				return nil, err
			}
			if tr != nil {
				plan.tracks = append(plan.tracks, tr)
			}
		}
	}
	if plan.mvhd == nil || len(plan.tracks) == 0 {
		return nil, errors.New("no playable tracks in moov")
	}
	var codecs []string
	hasVideo := false
	for _, tr := range plan.tracks {
		if tr.handler == "vide" {
			hasVideo = true
		}
		if tr.codec != "" {
			codecs = append(codecs, tr.codec)
		}
	}
	if !hasVideo || len(codecs) == 0 {
		return nil, errors.New("missing video track or codec string")
	}
	plan.mime = fmt.Sprintf(`video/mp4; codecs="%s"`, strings.Join(codecs, ", "))
	plan.initSeg = buildFMP4Init(plan)
	plan.fragments = planFMP4Fragments(plan.tracks)
	if len(plan.fragments) == 0 {
		return nil, errors.New("no media samples")
	}
	return plan, nil
}

func parseMVHD(body []byte) (timescale uint32, duration uint64, err error) {
	if len(body) < 20 {
		return 0, 0, errors.New("short mvhd")
	}
	switch body[0] {
	case 0:
		timescale = binary.BigEndian.Uint32(body[12:16])
		duration = uint64(binary.BigEndian.Uint32(body[16:20]))
	case 1:
		if len(body) < 32 {
			return 0, 0, errors.New("short mvhd v1")
		}
		timescale = binary.BigEndian.Uint32(body[20:24])
		duration = binary.BigEndian.Uint64(body[24:32])
	default:
		return 0, 0, errors.New("unsupported mvhd version")
	}
	if timescale == 0 {
		return 0, 0, errors.New("zero mvhd timescale")
	}
	return timescale, duration, nil
}

func zeroMVHDDuration(box []byte) []byte {
	out := append([]byte(nil), box...)
	hdr := boxHeaderLen(out)
	body := out[hdr:]
	if len(body) >= 20 && body[0] == 0 {
		binary.BigEndian.PutUint32(body[16:20], 0)
	} else if len(body) >= 32 && body[0] == 1 {
		binary.BigEndian.PutUint64(body[24:32], 0)
	}
	return out
}

func zeroTKHDDuration(box []byte) []byte {
	out := append([]byte(nil), box...)
	hdr := boxHeaderLen(out)
	body := out[hdr:]
	if len(body) >= 24 && body[0] == 0 {
		binary.BigEndian.PutUint32(body[20:24], 0)
	} else if len(body) >= 36 && body[0] == 1 {
		binary.BigEndian.PutUint64(body[28:36], 0)
	}
	return out
}

func zeroMDHDDuration(box []byte) []byte {
	out := append([]byte(nil), box...)
	hdr := boxHeaderLen(out)
	body := out[hdr:]
	if len(body) >= 20 && body[0] == 0 {
		binary.BigEndian.PutUint32(body[16:20], 0)
	} else if len(body) >= 32 && body[0] == 1 {
		binary.BigEndian.PutUint64(body[24:32], 0)
	}
	return out
}

func boxHeaderLen(b []byte) int {
	if len(b) >= 16 && binary.BigEndian.Uint32(b[0:4]) == 1 {
		return 16
	}
	return 8
}

func parseFMP4Track(moov []byte, trak rawBox, fileSize int64) (*fmp4Track, error) {
	tkhd, ok := findBox(moov, trak.body, trak.end, "tkhd")
	if !ok {
		return nil, nil
	}
	mdia, ok := findBox(moov, trak.body, trak.end, "mdia")
	if !ok {
		return nil, nil
	}
	hdlr, ok := findBox(moov, mdia.body, mdia.end, "hdlr")
	if !ok || hdlr.end-hdlr.body < 12 {
		return nil, nil
	}
	handler := string(moov[hdlr.body+8 : hdlr.body+12])
	if handler != "vide" && handler != "soun" {
		return nil, nil
	}
	mdhd, ok := findBox(moov, mdia.body, mdia.end, "mdhd")
	if !ok {
		return nil, errors.New("missing mdhd")
	}
	minf, ok := findBox(moov, mdia.body, mdia.end, "minf")
	if !ok {
		return nil, errors.New("missing minf")
	}
	stbl, ok := findBox(moov, minf.body, minf.end, "stbl")
	if !ok {
		return nil, errors.New("missing stbl")
	}
	dinf, ok := findBox(moov, minf.body, minf.end, "dinf")
	if !ok {
		return nil, errors.New("missing dinf")
	}
	mediaHdrName := "vmhd"
	if handler == "soun" {
		mediaHdrName = "smhd"
	}
	mediaHdr, ok := findBox(moov, minf.body, minf.end, mediaHdrName)
	if !ok {
		return nil, fmt.Errorf("missing %s", mediaHdrName)
	}
	trackID, err := parseTKHDTrackID(moov[tkhd.body:tkhd.end])
	if err != nil {
		return nil, err
	}
	timescale, duration, err := parseMVHD(moov[mdhd.body:mdhd.end]) // mdhd has identical version/timescale/duration offsets
	if err != nil {
		return nil, err
	}

	stblKids, err := scanBoxes(moov, stbl.body, stbl.end)
	if err != nil {
		return nil, err
	}
	boxes := map[string]rawBox{}
	for _, k := range stblKids {
		boxes[k.typ] = k
	}
	stsd, ok := boxes["stsd"]
	if !ok {
		return nil, errors.New("missing stsd")
	}
	codec, err := extractCodecString(moov[stsd.body:stsd.end], handler)
	if err != nil {
		return nil, err
	}

	samples, hasCTTS, signedCTTS, err := parseTrackSamples(moov, boxes, handler == "vide", fileSize)
	if err != nil {
		return nil, err
	}
	if len(samples) == 0 {
		return nil, nil
	}

	tr := &fmp4Track{
		id:         trackID,
		handler:    handler,
		timescale:  timescale,
		duration:   duration,
		codec:      codec,
		tkhd:       append([]byte(nil), moov[tkhd.start:tkhd.end]...),
		mdhd:       append([]byte(nil), moov[mdhd.start:mdhd.end]...),
		hdlr:       append([]byte(nil), moov[hdlr.start:hdlr.end]...),
		mediaHdr:   append([]byte(nil), moov[mediaHdr.start:mediaHdr.end]...),
		dinf:       append([]byte(nil), moov[dinf.start:dinf.end]...),
		stsd:       append([]byte(nil), moov[stsd.start:stsd.end]...),
		hasCTTS:    hasCTTS,
		signedCTTS: signedCTTS,
		samples:    samples,
	}
	if edts, ok := findBox(moov, trak.body, trak.end, "edts"); ok {
		tr.edts = append([]byte(nil), moov[edts.start:edts.end]...)
	}
	return tr, nil
}

func parseTKHDTrackID(body []byte) (uint32, error) {
	if len(body) < 16 {
		return 0, errors.New("short tkhd")
	}
	switch body[0] {
	case 0:
		return binary.BigEndian.Uint32(body[12:16]), nil
	case 1:
		if len(body) < 24 {
			return 0, errors.New("short tkhd v1")
		}
		return binary.BigEndian.Uint32(body[20:24]), nil
	default:
		return 0, errors.New("unsupported tkhd version")
	}
}

func parseTrackSamples(moov []byte, boxes map[string]rawBox, isVideo bool, fileSize int64) ([]fmp4Sample, bool, bool, error) {
	full := func(name string, minLen int) ([]byte, bool) {
		b, ok := boxes[name]
		if !ok || b.end-b.body < minLen {
			return nil, false
		}
		return moov[b.body:b.end], true
	}

	// stsz: sample sizes
	stsz, ok := full("stsz", 12)
	if !ok {
		return nil, false, false, errors.New("missing stsz")
	}
	fixedSize := binary.BigEndian.Uint32(stsz[4:8])
	count := int(binary.BigEndian.Uint32(stsz[8:12]))
	if count == 0 {
		return nil, false, false, nil
	}
	if fixedSize == 0 && len(stsz) < 12+4*count {
		return nil, false, false, errors.New("short stsz")
	}
	samples := make([]fmp4Sample, count)
	for i := range samples {
		if fixedSize != 0 {
			samples[i].size = fixedSize
		} else {
			samples[i].size = binary.BigEndian.Uint32(stsz[12+4*i:])
		}
	}

	// stco / co64: chunk offsets
	var chunks []int64
	if stco, ok := full("stco", 8); ok {
		n := int(binary.BigEndian.Uint32(stco[4:8]))
		if len(stco) < 8+4*n {
			return nil, false, false, errors.New("short stco")
		}
		chunks = make([]int64, n)
		for i := range n {
			chunks[i] = int64(binary.BigEndian.Uint32(stco[8+4*i:]))
		}
	} else if co64, ok := full("co64", 8); ok {
		n := int(binary.BigEndian.Uint32(co64[4:8]))
		if len(co64) < 8+8*n {
			return nil, false, false, errors.New("short co64")
		}
		chunks = make([]int64, n)
		for i := range n {
			chunks[i] = int64(binary.BigEndian.Uint64(co64[8+8*i:]))
		}
	} else {
		return nil, false, false, errors.New("missing stco/co64")
	}

	// stsc: sample-to-chunk
	stsc, ok := full("stsc", 8)
	if !ok {
		return nil, false, false, errors.New("missing stsc")
	}
	stscCount := int(binary.BigEndian.Uint32(stsc[4:8]))
	if stscCount == 0 || len(stsc) < 8+12*stscCount {
		return nil, false, false, errors.New("short stsc")
	}
	idx := 0
	for e := range stscCount {
		first := int(binary.BigEndian.Uint32(stsc[8+12*e:]))
		per := int(binary.BigEndian.Uint32(stsc[12+12*e:]))
		last := len(chunks) + 1
		if e+1 < stscCount {
			last = int(binary.BigEndian.Uint32(stsc[8+12*(e+1):]))
		}
		if first < 1 || last > len(chunks)+1 || first > last {
			return nil, false, false, errors.New("invalid stsc")
		}
		for c := first; c < last; c++ {
			at := chunks[c-1]
			for range per {
				if idx >= count {
					return nil, false, false, errors.New("stsc exceeds sample count")
				}
				if at < 0 || at+int64(samples[idx].size) > fileSize {
					return nil, false, false, errors.New("sample offset out of bounds")
				}
				samples[idx].off = at
				at += int64(samples[idx].size)
				idx++
			}
		}
	}
	if idx != count {
		return nil, false, false, errors.New("stsc sample count mismatch")
	}

	// stts: decoding timestamps and durations
	stts, ok := full("stts", 8)
	if !ok {
		return nil, false, false, errors.New("missing stts")
	}
	sttsCount := int(binary.BigEndian.Uint32(stts[4:8]))
	if len(stts) < 8+8*sttsCount {
		return nil, false, false, errors.New("short stts")
	}
	idx = 0
	var dts uint64
	for e := range sttsCount {
		n := int(binary.BigEndian.Uint32(stts[8+8*e:]))
		delta := binary.BigEndian.Uint32(stts[12+8*e:])
		for range n {
			if idx >= count {
				break
			}
			samples[idx].dts = dts
			samples[idx].duration = delta
			dts += uint64(delta)
			idx++
		}
	}
	if idx != count {
		return nil, false, false, errors.New("stts sample count mismatch")
	}

	// ctts: composition time offsets (optional)
	hasCTTS, signedCTTS := false, false
	if ctts, ok := full("ctts", 8); ok {
		ver := ctts[0]
		cttsCount := int(binary.BigEndian.Uint32(ctts[4:8]))
		if len(ctts) < 8+8*cttsCount {
			return nil, false, false, errors.New("short ctts")
		}
		hasCTTS = cttsCount > 0
		signedCTTS = ver == 1
		idx = 0
		for e := range cttsCount {
			n := int(binary.BigEndian.Uint32(ctts[8+8*e:]))
			off := int32(binary.BigEndian.Uint32(ctts[12+8*e:]))
			for range n {
				if idx >= count {
					break
				}
				samples[idx].cto = off
				idx++
			}
		}
	}

	// stss: sync samples (keyframes)
	if isVideo {
		if stss, ok := full("stss", 8); ok {
			stssCount := int(binary.BigEndian.Uint32(stss[4:8]))
			if len(stss) < 8+4*stssCount {
				return nil, false, false, errors.New("short stss")
			}
			for i := range stssCount {
				snum := int(binary.BigEndian.Uint32(stss[8+4*i:]))
				if snum >= 1 && snum <= count {
					samples[snum-1].sync = true
				}
			}
			samples[0].sync = true
		} else {
			for i := range samples {
				samples[i].sync = true
			}
		}
	} else {
		for i := range samples {
			samples[i].sync = true
		}
	}

	return samples, hasCTTS, signedCTTS, nil
}

// extractCodecString reads stsd and builds an RFC 6381 codec string suitable
// for MediaSource.isTypeSupported / addSourceBuffer.
func extractCodecString(stsdBody []byte, handler string) (string, error) {
	if len(stsdBody) < 16 {
		return "", errors.New("short stsd")
	}
	entries, err := scanBoxes(stsdBody, 8, len(stsdBody))
	if err != nil || len(entries) == 0 {
		return "", errors.New("no sample entry in stsd")
	}
	entry := entries[0]
	switch entry.typ {
	case "avc1", "avc3":
		if entry.end-entry.body < 78 {
			return "", errors.New("short avc sample entry")
		}
		avcC, ok := findBox(stsdBody, entry.body+78, entry.end, "avcC")
		if !ok || avcC.end-avcC.body < 4 {
			return "", errors.New("missing avcC")
		}
		b := stsdBody[avcC.body:avcC.end]
		return fmt.Sprintf("%s.%02x%02x%02x", entry.typ, b[1], b[2], b[3]), nil

	case "hvc1", "hev1":
		if entry.end-entry.body < 78 {
			return "", errors.New("short hevc sample entry")
		}
		hvcC, ok := findBox(stsdBody, entry.body+78, entry.end, "hvcC")
		if !ok || hvcC.end-hvcC.body < 13 {
			return "", errors.New("missing hvcC")
		}
		return formatHEVCCodec(entry.typ, stsdBody[hvcC.body:hvcC.end]), nil

	case "mp4a":
		skip := 28
		if entry.end-entry.body >= 10 {
			switch binary.BigEndian.Uint16(stsdBody[entry.body+8 : entry.body+10]) {
			case 1:
				skip += 16
			case 2:
				skip += 36
			}
		}
		if entry.end-entry.body < skip {
			return "", errors.New("short mp4a sample entry")
		}
		esds, ok := findBox(stsdBody, entry.body+skip, entry.end, "esds")
		if !ok || esds.end-esds.body < 8 {
			return "mp4a.40.2", nil
		}
		return formatMP4ACodec(stsdBody[esds.body+4 : esds.end]), nil

	default:
		if handler == "vide" {
			return "", fmt.Errorf("unsupported video codec %q", entry.typ)
		}
		return "", fmt.Errorf("unsupported audio codec %q", entry.typ)
	}
}

func formatHEVCCodec(typ string, hvcC []byte) string {
	profileSpace := (hvcC[1] >> 6) & 0x03
	tierFlag := (hvcC[1] >> 5) & 0x01
	profileIDC := hvcC[1] & 0x1f
	compat := binary.BigEndian.Uint32(hvcC[2:6])
	// RFC 6381 / ISO 14496-15 E.3: reverse the 32 bits of general_profile_compatibility_flags.
	var rev uint32
	for i := range 32 {
		if (compat & (1 << i)) != 0 {
			rev |= 1 << (31 - i)
		}
	}
	levelIDC := hvcC[12]

	spaceStr := ""
	switch profileSpace {
	case 1:
		spaceStr = "A"
	case 2:
		spaceStr = "B"
	case 3:
		spaceStr = "C"
	}
	tierChar := "L"
	if tierFlag != 0 {
		tierChar = "H"
	}

	// Trailing zero constraint bytes are omitted; keep at least one if all zero?
	// RFC 6381 allows omitting all trailing zeros.
	constraints := hvcC[6:12]
	last := len(constraints)
	for last > 0 && constraints[last-1] == 0 {
		last--
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s.%s%d.%X.%s%d", typ, spaceStr, profileIDC, rev, tierChar, levelIDC)
	for i := range last {
		fmt.Fprintf(&b, ".%02X", constraints[i])
	}
	return b.String()
}

func formatMP4ACodec(esdsPayload []byte) string {
	// Walk ISO 14496-1 descriptors to find DecoderConfigDescriptor (0x04) and
	// DecoderSpecificInfo (0x05).
	readDescLen := func(b []byte, at int) (int, int) {
		val := 0
		for i := 0; i < 4 && at < len(b); i++ {
			c := b[at]
			at++
			val = (val << 7) | int(c&0x7f)
			if c&0x80 == 0 {
				break
			}
		}
		return val, at
	}
	oti := byte(0x40)
	aot := byte(2)
	var walk func(b []byte)
	walk = func(b []byte) {
		for at := 0; at < len(b); {
			tag := b[at]
			at++
			n, next := readDescLen(b, at)
			if next+n > len(b) {
				return
			}
			body := b[next : next+n]
			at = next + n
			switch tag {
			case 0x03: // ES_Descriptor
				if len(body) < 3 {
					continue
				}
				flags := body[2]
				off := 3
				if flags&0x80 != 0 {
					off += 2
				}
				if flags&0x40 != 0 && off < len(body) {
					off += 1 + int(body[off])
				}
				if flags&0x20 != 0 {
					off += 2
				}
				if off < len(body) {
					walk(body[off:])
				}
			case 0x04: // DecoderConfigDescriptor
				if len(body) >= 13 {
					oti = body[0]
					walk(body[13:])
				}
			case 0x05: // DecoderSpecificInfo (AudioSpecificConfig)
				if len(body) >= 1 {
					v := (body[0] >> 3) & 0x1f
					if v != 0 {
						aot = v
					}
				}
			}
		}
	}
	walk(esdsPayload)
	if oti == 0x40 {
		return fmt.Sprintf("mp4a.40.%d", aot)
	}
	return fmt.Sprintf("mp4a.%02x", oti)
}

func buildFMP4Init(plan *fmp4Plan) []byte {
	// ftyp: isom / iso5 / iso6 / mp41
	var ftypBody bytes.Buffer
	ftypBody.WriteString("isom")
	_ = binary.Write(&ftypBody, binary.BigEndian, uint32(512))
	ftypBody.WriteString("isomiso5iso6mp41")
	ftyp := wrapBox("ftyp", ftypBody.Bytes())

	var moovChildren [][]byte
	moovChildren = append(moovChildren, zeroMVHDDuration(plan.mvhd))

	emptyFullBox := func(typ string) []byte {
		return wrapBox(typ, make([]byte, 8)) // version=0, flags=0, entry_count=0
	}
	emptySTSZ := wrapBox("stsz", make([]byte, 12)) // version=0, flags=0, sample_size=0, sample_count=0

	for _, tr := range plan.tracks {
		stbl := wrapBoxes("stbl",
			tr.stsd,
			emptyFullBox("stts"),
			emptyFullBox("stsc"),
			emptySTSZ,
			emptyFullBox("stco"),
		)
		minf := wrapBoxes("minf", tr.mediaHdr, tr.dinf, stbl)
		mdia := wrapBoxes("mdia", zeroMDHDDuration(tr.mdhd), tr.hdlr, minf)
		var trakKids [][]byte
		trakKids = append(trakKids, zeroTKHDDuration(tr.tkhd))
		if len(tr.edts) > 0 {
			trakKids = append(trakKids, tr.edts)
		}
		trakKids = append(trakKids, mdia)
		moovChildren = append(moovChildren, wrapBoxes("trak", trakKids...))
	}

	// mvex: mehd + trex per track
	var mvexKids [][]byte
	if plan.movieDuration > 0 {
		mehd := make([]byte, 12)
		mehd[0] = 1 // version 1 (64-bit fragment_duration)
		binary.BigEndian.PutUint64(mehd[4:12], plan.movieDuration)
		mvexKids = append(mvexKids, wrapBox("mehd", mehd))
	}
	for _, tr := range plan.tracks {
		trex := make([]byte, 24)
		// version=0, flags=0 at 0..4
		binary.BigEndian.PutUint32(trex[4:8], tr.id)
		binary.BigEndian.PutUint32(trex[8:12], 1) // default_sample_description_index
		mvexKids = append(mvexKids, wrapBox("trex", trex))
	}
	moovChildren = append(moovChildren, wrapBoxes("mvex", mvexKids...))

	moov := wrapBoxes("moov", moovChildren...)
	out := make([]byte, 0, len(ftyp)+len(moov))
	out = append(out, ftyp...)
	out = append(out, moov...)
	return out
}

// planFMP4Fragments groups samples into keyframe-aligned fragments.
func planFMP4Fragments(tracks []*fmp4Track) []fmp4Fragment {
	var video *fmp4Track
	for _, tr := range tracks {
		if tr.handler == "vide" {
			video = tr
			break
		}
	}
	if video == nil || len(video.samples) == 0 {
		return nil
	}
	// Find video keyframe indices.
	var keyIdx []int
	for i, s := range video.samples {
		if s.sync || i == 0 {
			keyIdx = append(keyIdx, i)
		}
	}
	keyIdx = append(keyIdx, len(video.samples))

	// Track next audio sample index per non-video track.
	cursors := make(map[uint32]int, len(tracks))
	frags := make([]fmp4Fragment, 0, len(keyIdx)-1)

	for fi := 0; fi < len(keyIdx)-1; fi++ {
		vStart, vEnd := keyIdx[fi], keyIdx[fi+1]
		isLast := fi == len(keyIdx)-2
		// End time of this fragment in seconds (from next keyframe's DTS).
		var vEndSec float64
		if !isLast {
			vEndSec = float64(video.samples[vEnd].dts) / float64(video.timescale)
		}

		frag := fmp4Fragment{seq: uint32(fi + 1)}
		for _, tr := range tracks {
			var sStart, sEnd int
			if tr == video {
				sStart, sEnd = vStart, vEnd
			} else {
				sStart = cursors[tr.id]
				if isLast {
					sEnd = len(tr.samples)
				} else {
					limitDTS := uint64(vEndSec * float64(tr.timescale))
					sEnd = sStart + sort.Search(len(tr.samples)-sStart, func(i int) bool {
						return tr.samples[sStart+i].dts >= limitDTS
					})
				}
				cursors[tr.id] = sEnd
			}
			if sStart >= sEnd {
				continue
			}
			frag.slices = append(frag.slices, fmp4TrackSlice{track: tr, start: sStart, end: sEnd})
			for i := sStart; i < sEnd; i++ {
				s := tr.samples[i]
				if end := s.off + int64(s.size); end > frag.maxEnd {
					frag.maxEnd = end
				}
				frag.mdatSize += uint64(s.size)
			}
		}
		if len(frag.slices) > 0 {
			frags = append(frags, frag)
		}
	}
	return frags
}

// buildMOOF serializes the moof box for frag, computing exact data_offset
// values pointing into the immediately following mdat box.
func buildMOOF(frag fmp4Fragment) []byte {
	mfhd := make([]byte, 8)
	binary.BigEndian.PutUint32(mfhd[4:8], frag.seq)
	mfhdBox := wrapBox("mfhd", mfhd)

	trafs := make([][]byte, len(frag.slices))
	dataOffsetPos := make([]int, len(frag.slices)) // offset inside each traf where trun.data_offset sits
	totalSize := 8 + len(mfhdBox)

	for i, sl := range frag.slices {
		tr := sl.track
		n := sl.end - sl.start

		// tfhd: flags = 0x020000 (default-base-is-moof)
		tfhd := make([]byte, 8)
		tfhd[1] = 0x02 // flags = 0x020000
		binary.BigEndian.PutUint32(tfhd[4:8], tr.id)
		tfhdBox := wrapBox("tfhd", tfhd)

		// tfdt: version 1 (64-bit baseMediaDecodeTime)
		tfdt := make([]byte, 12)
		tfdt[0] = 1
		binary.BigEndian.PutUint64(tfdt[4:12], tr.samples[sl.start].dts)
		tfdtBox := wrapBox("tfdt", tfdt)

		// trun
		isVideo := tr.handler == "vide"
		flags := uint32(0x000001 | 0x000100 | 0x000200) // data_offset | duration | size
		rowBytes := 8
		if isVideo {
			flags |= 0x000400 // sample_flags
			rowBytes += 4
		}
		if tr.hasCTTS {
			flags |= 0x000800 // sample_composition_time_offset
			rowBytes += 4
		}
		trun := make([]byte, 12+n*rowBytes)
		if tr.signedCTTS {
			trun[0] = 1
		}
		trun[1] = byte(flags >> 16)
		trun[2] = byte(flags >> 8)
		trun[3] = byte(flags)
		binary.BigEndian.PutUint32(trun[4:8], uint32(n))
		// data_offset at trun[8:12] filled once total moof size is known.
		at := 12
		for idx := sl.start; idx < sl.end; idx++ {
			s := tr.samples[idx]
			binary.BigEndian.PutUint32(trun[at:at+4], s.duration)
			at += 4
			binary.BigEndian.PutUint32(trun[at:at+4], s.size)
			at += 4
			if isVideo {
				var sf uint32 = 0x01010000 // non-sync (depends_on=1, is_non_sync=1)
				if s.sync {
					sf = 0x02000000 // sync (depends_on=2, is_non_sync=0)
				}
				binary.BigEndian.PutUint32(trun[at:at+4], sf)
				at += 4
			}
			if tr.hasCTTS {
				binary.BigEndian.PutUint32(trun[at:at+4], uint32(s.cto))
				at += 4
			}
		}
		trunBox := wrapBox("trun", trun)
		traf := wrapBoxes("traf", tfhdBox, tfdtBox, trunBox)
		// Position of trun data_offset inside traf: 8 (traf hdr) + len(tfhdBox) + len(tfdtBox) + 8 (trun hdr) + 8
		dataOffsetPos[i] = 8 + len(tfhdBox) + len(tfdtBox) + 16
		trafs[i] = traf
		totalSize += len(traf)
	}

	// Patch data_offset for each traf: moof size + 8 (mdat header) + cumulative track bytes
	mdatOff := uint32(totalSize + 8)
	for i, sl := range frag.slices {
		binary.BigEndian.PutUint32(trafs[i][dataOffsetPos[i]:dataOffsetPos[i]+4], mdatOff)
		for idx := sl.start; idx < sl.end; idx++ {
			mdatOff += sl.track.samples[idx].size
		}
	}

	out := make([]byte, 0, totalSize)
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(totalSize))
	copy(hdr[4:8], "moof")
	out = append(out, hdr[:]...)
	out = append(out, mfhdBox...)
	for _, t := range trafs {
		out = append(out, t...)
	}
	return out
}

// writeFMP4Stream streams a lossless fragmented MP4 built from the source file
// at path. For growing files (j != nil), it waits for each fragment's bytes as
// they become ready.
func writeFMP4Stream(w http.ResponseWriter, r *http.Request, path string, j *job) {
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	var totalSize int64
	var waitReady func(ctx context.Context, need int64) error
	if j != nil {
		totalSize = j.total.Load()
		if totalSize <= 0 {
			http.Error(w, "fmp4 unavailable", http.StatusUnprocessableEntity)
			return
		}
		waitReady = func(ctx context.Context, need int64) error {
			for j.ready.Load() < need {
				changed := j.changed()
				if j.ready.Load() >= need {
					return nil
				}
				if j.Finished() {
					if j.err != nil || j.ready.Load() < need {
						return errors.New("stream aborted before ready")
					}
					return nil
				}
				select {
				case <-changed:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
	} else {
		st, err := f.Stat()
		if err != nil || st.Size() == 0 {
			http.NotFound(w, r)
			return
		}
		totalSize = st.Size()
	}

	moov, err := readMoovFromFile(r.Context(), f, totalSize, waitReady)
	if err != nil {
		http.Error(w, "fmp4 unavailable", http.StatusUnprocessableEntity)
		return
	}
	plan, err := buildFMP4Plan(moov, totalSize)
	if err != nil {
		http.Error(w, "fmp4 unavailable", http.StatusUnprocessableEntity)
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Media-Mime", plan.mime)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}

	flusher, _ := w.(http.Flusher)
	if _, err := w.Write(plan.initSeg); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}

	var sampleBuf []byte
	var mdatHdr [8]byte
	for _, frag := range plan.fragments {
		if waitReady != nil {
			if err := waitReady(r.Context(), frag.maxEnd); err != nil {
				return
			}
		}
		if r.Context().Err() != nil {
			return
		}
		moof := buildMOOF(frag)
		if _, err := w.Write(moof); err != nil {
			return
		}
		binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(8+frag.mdatSize))
		copy(mdatHdr[4:8], "mdat")
		if _, err := w.Write(mdatHdr[:]); err != nil {
			return
		}
		for _, sl := range frag.slices {
			for idx := sl.start; idx < sl.end; idx++ {
				s := sl.track.samples[idx]
				if int(s.size) > cap(sampleBuf) {
					sampleBuf = make([]byte, s.size)
				}
				buf := sampleBuf[:s.size]
				if _, err := f.ReadAt(buf, s.off); err != nil {
					return
				}
				if _, err := w.Write(buf); err != nil {
					return
				}
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// writeFMP4ToWriter is a helper used by tests to remux an entire local MP4 into w.
func writeFMP4ToWriter(path string, w io.Writer) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	moov, err := readMoovFromFile(context.Background(), f, st.Size(), nil)
	if err != nil {
		return "", err
	}
	plan, err := buildFMP4Plan(moov, st.Size())
	if err != nil {
		return "", err
	}
	if _, err := w.Write(plan.initSeg); err != nil {
		return "", err
	}
	var sampleBuf []byte
	var mdatHdr [8]byte
	for _, frag := range plan.fragments {
		moof := buildMOOF(frag)
		if _, err := w.Write(moof); err != nil {
			return "", err
		}
		binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(8+frag.mdatSize))
		copy(mdatHdr[4:8], "mdat")
		if _, err := w.Write(mdatHdr[:]); err != nil {
			return "", err
		}
		for _, sl := range frag.slices {
			for idx := sl.start; idx < sl.end; idx++ {
				s := sl.track.samples[idx]
				if int(s.size) > cap(sampleBuf) {
					sampleBuf = make([]byte, s.size)
				}
				buf := sampleBuf[:s.size]
				if _, err := f.ReadAt(buf, s.off); err != nil {
					return "", err
				}
				if _, err := w.Write(buf); err != nil {
					return "", err
				}
			}
		}
	}
	return plan.mime, nil
}
