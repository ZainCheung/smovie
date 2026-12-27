package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildSyntheticMP4 builds a valid two-track (HEVC/AVC + AAC) non-fragmented
// MP4 in memory with known sample payloads for deterministic fMP4 tests.
func buildSyntheticMP4(t *testing.T, videoEntryType string, useSignedCTTS bool) ([]byte, [][]byte, [][]byte) {
	t.Helper()

	vPayloads := [][]byte{
		[]byte("VFRAME-0-IDR-0000"),
		[]byte("VFRAME-1-P-11111"),
		[]byte("VFRAME-2-B-22"),
		[]byte("VFRAME-3-IDR-333333"),
		[]byte("VFRAME-4-P-4444"),
	}
	aPayloads := [][]byte{
		[]byte("AA00"),
		[]byte("AA1111"),
		[]byte("AA222222"),
		[]byte("AA33"),
	}

	ftypBody := bytes.NewBuffer(nil)
	ftypBody.WriteString("isom")
	_ = binary.Write(ftypBody, binary.BigEndian, uint32(512))
	ftypBody.WriteString("isomiso2mp41")
	ftyp := wrapBox("ftyp", ftypBody.Bytes())

	// Build video stsd
	var vCfgBox []byte
	if videoEntryType == "hvc1" {
		// Minimal 23-byte hvcC: Main profile (1), compat 0x60000000 (bit-reversed = 6),
		// constraint 0x90 0x00..., level 120 (L120).
		hvcC := make([]byte, 23)
		hvcC[0] = 1
		hvcC[1] = 0x01 // space=0, tier=0 (L), profile_idc=1
		binary.BigEndian.PutUint32(hvcC[2:6], 0x60000000)
		hvcC[6] = 0x90
		hvcC[12] = 120
		vCfgBox = wrapBox("hvcC", hvcC)
	} else {
		// Minimal avcC: profile 0x64, compat 0x00, level 0x28
		avcC := []byte{1, 0x64, 0x00, 0x28, 0xff, 0xe0, 0x00}
		vCfgBox = wrapBox("avcC", avcC)
	}
	vSampleEntryBody := make([]byte, 78)
	binary.BigEndian.PutUint16(vSampleEntryBody[6:8], 1)     // data_reference_index
	binary.BigEndian.PutUint16(vSampleEntryBody[24:26], 640) // width
	binary.BigEndian.PutUint16(vSampleEntryBody[26:28], 360) // height
	vSampleEntry := wrapBox(videoEntryType, append(vSampleEntryBody, vCfgBox...))
	vStsdBody := make([]byte, 8)
	binary.BigEndian.PutUint32(vStsdBody[4:8], 1)
	vStsd := wrapBox("stsd", append(vStsdBody, vSampleEntry...))

	// Build audio stsd (mp4a + esds with OTI 0x40, AOT 2 -> mp4a.40.2)
	// ES_Descriptor(0x03) -> DecoderConfigDescriptor(0x04) -> DecoderSpecificInfo(0x05)
	dsi := []byte{0x05, 0x02, 0x12, 0x10} // AOT=2 (00010b << 3 = 0x10), freqIdx=4 (44100), ch=2
	dcd := append([]byte{0x04, byte(13 + len(dsi)), 0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, dsi...)
	esd := append([]byte{0x03, byte(3 + len(dcd)), 0x00, 0x01, 0x00}, dcd...)
	esds := wrapBox("esds", append([]byte{0, 0, 0, 0}, esd...))
	aSampleEntryBody := make([]byte, 28)
	binary.BigEndian.PutUint16(aSampleEntryBody[6:8], 1)
	binary.BigEndian.PutUint16(aSampleEntryBody[16:18], 2) // channels
	binary.BigEndian.PutUint16(aSampleEntryBody[18:20], 16)
	binary.BigEndian.PutUint32(aSampleEntryBody[24:28], 44100<<16)
	aSampleEntry := wrapBox("mp4a", append(aSampleEntryBody, esds...))
	aStsdBody := make([]byte, 8)
	binary.BigEndian.PutUint32(aStsdBody[4:8], 1)
	aStsd := wrapBox("stsd", append(aStsdBody, aSampleEntry...))

	// Build mdat payload (all video samples then all audio samples)
	var mdatBody bytes.Buffer
	vRelOffs := make([]int, len(vPayloads))
	for i, p := range vPayloads {
		vRelOffs[i] = mdatBody.Len()
		mdatBody.Write(p)
	}
	aRelOffs := make([]int, len(aPayloads))
	for i, p := range aPayloads {
		aRelOffs[i] = mdatBody.Len()
		mdatBody.Write(p)
	}

	buildMoov := func(mdatDataStart uint32) []byte {
		// mvhd (v0): timescale=1000, duration=2500
		mvhd := make([]byte, 100)
		binary.BigEndian.PutUint32(mvhd[12:16], 1000)
		binary.BigEndian.PutUint32(mvhd[16:20], 2500)
		mvhdBox := wrapBox("mvhd", mvhd)

		makeTKHD := func(id uint32, dur uint32) []byte {
			b := make([]byte, 84)
			b[3] = 3
			binary.BigEndian.PutUint32(b[12:16], id)
			binary.BigEndian.PutUint32(b[20:24], dur)
			return wrapBox("tkhd", b)
		}
		makeMDHD := func(ts, dur uint32) []byte {
			b := make([]byte, 24)
			binary.BigEndian.PutUint32(b[12:16], ts)
			binary.BigEndian.PutUint32(b[16:20], dur)
			return wrapBox("mdhd", b)
		}
		makeHDLR := func(handler string) []byte {
			b := make([]byte, 25)
			copy(b[8:12], handler)
			return wrapBox("hdlr", b)
		}
		dref := wrapBox("dref", []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 12, 'u', 'r', 'l', ' ', 0, 0, 0, 1})
		dinf := wrapBox("dinf", dref)

		// Video tables: 5 samples, timescale=1000, duration=500ms each; keyframes at 1 and 4
		vStts := make([]byte, 16)
		binary.BigEndian.PutUint32(vStts[4:8], 1)
		binary.BigEndian.PutUint32(vStts[8:12], uint32(len(vPayloads)))
		binary.BigEndian.PutUint32(vStts[12:16], 500)

		vStss := make([]byte, 16)
		binary.BigEndian.PutUint32(vStss[4:8], 2)
		binary.BigEndian.PutUint32(vStss[8:12], 1)
		binary.BigEndian.PutUint32(vStss[12:16], 4)

		vCtts := make([]byte, 8+8*len(vPayloads))
		if useSignedCTTS {
			vCtts[0] = 1
		}
		binary.BigEndian.PutUint32(vCtts[4:8], uint32(len(vPayloads)))
		cttsVals := []int32{200, 500, 0, 200, 0}
		if useSignedCTTS {
			cttsVals = []int32{200, 500, -100, 200, -50}
		}
		for i, cto := range cttsVals {
			binary.BigEndian.PutUint32(vCtts[8+8*i:], 1)
			binary.BigEndian.PutUint32(vCtts[12+8*i:], uint32(cto))
		}

		vStsc := make([]byte, 20)
		binary.BigEndian.PutUint32(vStsc[4:8], 1)
		binary.BigEndian.PutUint32(vStsc[8:12], 1)
		binary.BigEndian.PutUint32(vStsc[12:16], uint32(len(vPayloads)))
		binary.BigEndian.PutUint32(vStsc[16:20], 1)

		vStsz := make([]byte, 12+4*len(vPayloads))
		binary.BigEndian.PutUint32(vStsz[8:12], uint32(len(vPayloads)))
		for i, p := range vPayloads {
			binary.BigEndian.PutUint32(vStsz[12+4*i:], uint32(len(p)))
		}

		vStco := make([]byte, 12)
		binary.BigEndian.PutUint32(vStco[4:8], 1)
		binary.BigEndian.PutUint32(vStco[8:12], mdatDataStart+uint32(vRelOffs[0]))

		vStbl := wrapBoxes("stbl",
			vStsd,
			wrapBox("stts", vStts),
			wrapBox("stss", vStss),
			wrapBox("ctts", vCtts),
			wrapBox("stsc", vStsc),
			wrapBox("stsz", vStsz),
			wrapBox("stco", vStco),
		)
		vMinf := wrapBoxes("minf", wrapBox("vmhd", make([]byte, 12)), dinf, vStbl)
		vMdia := wrapBoxes("mdia", makeMDHD(1000, 2500), makeHDLR("vide"), vMinf)
		vElst := make([]byte, 20)
		binary.BigEndian.PutUint32(vElst[4:8], 1)
		binary.BigEndian.PutUint32(vElst[8:12], 2500)
		binary.BigEndian.PutUint32(vElst[12:16], 200)
		binary.BigEndian.PutUint16(vElst[16:18], 1)
		vTrak := wrapBoxes("trak", makeTKHD(1, 2500), wrapBox("edts", wrapBox("elst", vElst)), vMdia)

		// Audio tables: 4 samples, timescale=1000, duration=625ms each
		aStts := make([]byte, 16)
		binary.BigEndian.PutUint32(aStts[4:8], 1)
		binary.BigEndian.PutUint32(aStts[8:12], uint32(len(aPayloads)))
		binary.BigEndian.PutUint32(aStts[12:16], 625)

		aStsc := make([]byte, 20)
		binary.BigEndian.PutUint32(aStsc[4:8], 1)
		binary.BigEndian.PutUint32(aStsc[8:12], 1)
		binary.BigEndian.PutUint32(aStsc[12:16], uint32(len(aPayloads)))
		binary.BigEndian.PutUint32(aStsc[16:20], 1)

		aStsz := make([]byte, 12+4*len(aPayloads))
		binary.BigEndian.PutUint32(aStsz[8:12], uint32(len(aPayloads)))
		for i, p := range aPayloads {
			binary.BigEndian.PutUint32(aStsz[12+4*i:], uint32(len(p)))
		}

		aStco := make([]byte, 12)
		binary.BigEndian.PutUint32(aStco[4:8], 1)
		binary.BigEndian.PutUint32(aStco[8:12], mdatDataStart+uint32(aRelOffs[0]))

		aStbl := wrapBoxes("stbl",
			aStsd,
			wrapBox("stts", aStts),
			wrapBox("stsc", aStsc),
			wrapBox("stsz", aStsz),
			wrapBox("stco", aStco),
		)
		aMinf := wrapBoxes("minf", wrapBox("smhd", make([]byte, 8)), dinf, aStbl)
		aMdia := wrapBoxes("mdia", makeMDHD(1000, 2500), makeHDLR("soun"), aMinf)
		aTrak := wrapBoxes("trak", makeTKHD(2, 2500), aMdia)

		return wrapBoxes("moov", mvhdBox, vTrak, aTrak)
	}

	// First pass to compute exact moov length, then patch chunk offsets.
	moov0 := buildMoov(0)
	mdatDataStart := uint32(len(ftyp) + len(moov0) + 8)
	moov := buildMoov(mdatDataStart)
	mdat := wrapBox("mdat", mdatBody.Bytes())

	var out bytes.Buffer
	out.Write(ftyp)
	out.Write(moov)
	out.Write(mdat)
	return out.Bytes(), vPayloads, aPayloads
}

func TestFMP4RemuxHEVCAndAVC(t *testing.T) {
	cases := []struct {
		name       string
		entry      string
		signedCTTS bool
		wantMime   string
	}{
		{
			name:       "hevc_unsigned_ctts",
			entry:      "hvc1",
			signedCTTS: false,
			wantMime:   `video/mp4; codecs="hvc1.1.6.L120.90, mp4a.40.2"`,
		},
		{
			name:       "avc_signed_ctts",
			entry:      "avc1",
			signedCTTS: true,
			wantMime:   `video/mp4; codecs="avc1.640028, mp4a.40.2"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, vPayloads, aPayloads := buildSyntheticMP4(t, tc.entry, tc.signedCTTS)
			dir := t.TempDir()
			srcPath := filepath.Join(dir, "sample.mp4")
			if err := os.WriteFile(srcPath, raw, 0o644); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			mime, err := writeFMP4ToWriter(srcPath, &out)
			if err != nil {
				t.Fatalf("writeFMP4ToWriter failed: %v", err)
			}
			if mime != tc.wantMime {
				t.Fatalf("mime = %q, want %q", mime, tc.wantMime)
			}

			fmp4 := out.Bytes()
			top, err := scanBoxes(fmp4, 0, len(fmp4))
			if err != nil {
				t.Fatalf("scanBoxes failed: %v", err)
			}
			// Expect: ftyp, moov, moof, mdat, moof, mdat (2 keyframes -> 2 fragments)
			wantTypes := []string{"ftyp", "moov", "moof", "mdat", "moof", "mdat"}
			if len(top) != len(wantTypes) {
				t.Fatalf("top boxes = %d, want %d", len(top), len(wantTypes))
			}
			for i, wt := range wantTypes {
				if top[i].typ != wt {
					t.Fatalf("top[%d] = %q, want %q", i, top[i].typ, wt)
				}
			}

			// Verify mvex/mehd/trex exist in moov
			moovBox := top[1]
			mvex, ok := findBox(fmp4, moovBox.body, moovBox.end, "mvex")
			if !ok {
				t.Fatal("missing mvex in init moov")
			}
			if _, ok := findBox(fmp4, mvex.body, mvex.end, "mehd"); !ok {
				t.Fatal("missing mehd in mvex")
			}

			// Reconstruct every sample payload via moof trun data_offset + sizes and verify byte-exact equality.
			var gotV, gotA [][]byte
			for fi := 2; fi < len(top); fi += 2 {
				moof := top[fi]
				moofKids, err := scanBoxes(fmp4, moof.body, moof.end)
				if err != nil {
					t.Fatalf("scan moof: %v", err)
				}
				for _, k := range moofKids {
					if k.typ != "traf" {
						continue
					}
					tfhd, ok := findBox(fmp4, k.body, k.end, "tfhd")
					if !ok {
						t.Fatal("missing tfhd")
					}
					trackID := binary.BigEndian.Uint32(fmp4[tfhd.body+4 : tfhd.body+8])
					trun, ok := findBox(fmp4, k.body, k.end, "trun")
					if !ok {
						t.Fatal("missing trun")
					}
					tb := fmp4[trun.body:trun.end]
					flags := uint32(tb[1])<<16 | uint32(tb[2])<<8 | uint32(tb[3])
					sampleCount := int(binary.BigEndian.Uint32(tb[4:8]))
					dataOff := int(int32(binary.BigEndian.Uint32(tb[8:12])))
					at := 12
					pos := moof.start + dataOff
					for range sampleCount {
						if flags&0x000100 != 0 {
							at += 4 // duration
						}
						sz := int(binary.BigEndian.Uint32(tb[at : at+4]))
						at += 4
						if flags&0x000400 != 0 {
							at += 4 // sample_flags
						}
						if flags&0x000800 != 0 {
							at += 4 // cto
						}
						payload := append([]byte(nil), fmp4[pos:pos+sz]...)
						pos += sz
						if trackID == 1 {
							gotV = append(gotV, payload)
						} else {
							gotA = append(gotA, payload)
						}
					}
				}
			}

			if len(gotV) != len(vPayloads) {
				t.Fatalf("video samples = %d, want %d", len(gotV), len(vPayloads))
			}
			for i := range vPayloads {
				if !bytes.Equal(gotV[i], vPayloads[i]) {
					t.Fatalf("video sample %d = %q, want %q", i, gotV[i], vPayloads[i])
				}
			}
			if len(gotA) != len(aPayloads) {
				t.Fatalf("audio samples = %d, want %d", len(gotA), len(aPayloads))
			}
			for i := range aPayloads {
				if !bytes.Equal(gotA[i], aPayloads[i]) {
					t.Fatalf("audio sample %d = %q, want %q", i, gotA[i], aPayloads[i])
				}
			}
		})
	}
}

func TestMediaServerFMP4CachedAndGrowing(t *testing.T) {
	raw, _, _ := buildSyntheticMP4(t, "hvc1", false)
	lib := &library{dir: t.TempDir(), jobs: map[string]*job{}, quals: map[string][]int{}}
	srv, err := startMediaServer(lib, playerEvents{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cached episode
	const cachedKey = "10001"
	if err := os.WriteFile(lib.path(cachedKey), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(srv.base + "/media/" + cachedKey + ".fmp4")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cached status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Media-Mime"); got != `video/mp4; codecs="hvc1.1.6.L120.90, mp4a.40.2"` {
		t.Fatalf("X-Media-Mime = %q", got)
	}
	cachedBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(cachedBody) == 0 {
		t.Fatal("empty fmp4 response")
	}

	// 2. Growing (streaming) episode
	const streamKey = "10002"
	if err := os.WriteFile(lib.partPath(streamKey), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-create file and feed bytes progressively in a goroutine.
	f, err := os.Create(lib.path(streamKey))
	if err != nil {
		t.Fatal(err)
	}
	j := &job{done: make(chan struct{})}
	j.total.Store(int64(len(raw)))
	j.stream.Store(true)
	lib.mu.Lock()
	lib.jobs[streamKey] = j
	lib.mu.Unlock()

	go func() {
		defer close(j.done)
		defer f.Close()
		chunk := max(len(raw)/4, 64)
		for off := 0; off < len(raw); off += chunk {
			end := min(off+chunk, len(raw))
			_, _ = f.Write(raw[off:end])
			j.ready.Store(int64(end))
			j.notify()
			time.Sleep(15 * time.Millisecond)
		}
	}()

	sresp, err := http.Get(srv.base + "/media/" + streamKey + ".fmp4")
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("streaming status = %d, want 200", sresp.StatusCode)
	}
	streamBody, err := io.ReadAll(sresp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(streamBody, cachedBody) {
		t.Fatalf("streaming fmp4 (%d bytes) differs from cached fmp4 (%d bytes)", len(streamBody), len(cachedBody))
	}

	// 3. Verify /player embeds HIGH_RATE_MSE matching runtime.GOOS
	presp, err := http.Get(srv.playerURL())
	if err != nil {
		t.Fatal(err)
	}
	defer presp.Body.Close()
	htmlBytes, err := io.ReadAll(presp.Body)
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	wantFlag := "HIGH_RATE_MSE = false"
	if runtime.GOOS == "darwin" {
		wantFlag = "HIGH_RATE_MSE = true"
	}
	if !strings.Contains(html, wantFlag) {
		t.Fatalf("player HTML missing %q", wantFlag)
	}
	if !strings.Contains(html, ".fmp4") || !strings.Contains(html, "attachMSE") {
		t.Fatal("player HTML missing MSE high-rate pipeline")
	}

	// 4. Corrupt/non-MP4 file returns 422 so the player cleanly falls back to native MP4
	const badKey = "10003"
	if err := os.WriteFile(lib.path(badKey), []byte("not-an-mp4"), 0o644); err != nil {
		t.Fatal(err)
	}
	bresp, err := http.Get(srv.base + "/media/" + badKey + ".fmp4")
	if err != nil {
		t.Fatal(err)
	}
	bresp.Body.Close()
	if bresp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("bad mp4 status = %d, want 422", bresp.StatusCode)
	}
}
