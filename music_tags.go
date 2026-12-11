package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
)

// audioTag is the subset of embedded metadata the music library needs.
// Parsing is intentionally tolerant: malformed or truncated tags must never
// fail a scan, they only leave fields empty.
type audioTag struct {
	Title       string
	Artist      string
	AlbumArtist string
	Album       string
	Genres      []string
	Year        int
	Track       int
	Disc        int
	Duration    float64
	Picture     []byte
	PictureMIME string
}

// audioContainers maps a file extension to the container name reported to clients.
var audioContainers = map[string]string{
	".mp3":  "mp3",
	".m4a":  "m4a",
	".m4b":  "m4a",
	".aac":  "aac",
	".flac": "flac",
	".ogg":  "ogg",
	".oga":  "ogg",
	".opus": "opus",
	".wav":  "wav",
	".wv":   "wv",
	".ape":  "ape",
	".wma":  "wma",
	".aiff": "aiff",
	".aif":  "aiff",
	".dsf":  "dsf",
	".dff":  "dff",
}

func isAudioPath(p string) bool {
	_, ok := audioContainers[strings.ToLower(filepath.Ext(p))]
	return ok
}

// audioContentType returns the response MIME type used for direct play.
func audioContentType(container string) string {
	switch container {
	case "mp3":
		return "audio/mpeg"
	case "m4a", "aac":
		return "audio/mp4"
	case "flac":
		return "audio/flac"
	case "ogg", "opus":
		return "audio/ogg"
	case "wav":
		return "audio/wav"
	case "aiff":
		return "audio/aiff"
	case "wv":
		return "audio/x-wavpack"
	case "ape":
		return "audio/x-ape"
	case "wma":
		return "audio/x-ms-wma"
	case "dsf", "dff":
		return "audio/x-dsf"
	}
	return "application/octet-stream"
}

// readAudioTags reads embedded tags and the container duration. Any error
// returns the zero value so callers can fall back to path based naming.
func readAudioTags(path string) audioTag {
	var t audioTag
	f, e := os.Open(path)
	if e != nil {
		return t
	}
	defer f.Close()
	fi, e := f.Stat()
	if e != nil || !fi.Mode().IsRegular() {
		return t
	}
	size := fi.Size()
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3", ".aac", ".wma", ".wv", ".ape":
		parseMP3(f, size, &t)
	case ".flac":
		parseFLAC(f, size, &t)
	case ".m4a", ".m4b":
		parseMP4(f, size, &t)
	case ".ogg", ".oga", ".opus":
		parseOgg(f, size, &t)
	case ".wav":
		parseWAV(f, size, &t)
	case ".aiff", ".aif":
		parseAIFF(f, size, &t)
	}
	return t
}

func readAt(f *os.File, off, n int64) []byte {
	if off < 0 || n <= 0 {
		return nil
	}
	b := make([]byte, n)
	if _, e := f.ReadAt(b, off); e != nil && e != io.EOF {
		return nil
	}
	return b
}

// ---------- text helpers ----------

func decodeLatin1(b []byte) string {
	out := make([]rune, 0, len(b))
	for _, c := range b {
		out = append(out, rune(c))
	}
	return string(out)
}

func decodeUTF16(b []byte, bigEndian bool) string {
	if len(b) < 2 {
		return ""
	}
	var order binary.ByteOrder = binary.LittleEndian
	if bigEndian {
		order = binary.BigEndian
	}
	if b[0] == 0xFF && b[1] == 0xFE {
		b, order = b[2:], binary.LittleEndian
	} else if b[0] == 0xFE && b[1] == 0xFF {
		b, order = b[2:], binary.BigEndian
	}
	units := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		units = append(units, order.Uint16(b[i:]))
	}
	return string(utf16.Decode(units))
}

// id3Text decodes a text frame body for the given ID3v2 encoding byte.
func id3Text(enc byte, b []byte) string {
	switch enc {
	case 1:
		return decodeUTF16(b, false)
	case 2:
		return decodeUTF16(b, true)
	case 3:
		return strings.TrimRight(string(b), "\x00")
	}
	return strings.TrimRight(decodeLatin1(b), "\x00")
}

func splitTextValues(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == 0 || r == '/' })
	out := []string{}
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseYear(s string) int {
	s = strings.TrimSpace(s)
	if len(s) < 4 {
		return 0
	}
	n, e := strconv.Atoi(s[:4])
	if e != nil || n < 1000 || n > 3000 {
		return 0
	}
	return n
}

// parsePair reads "3/12" style numbers, keeping the leading value.
func parsePair(s string) int {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	n, e := strconv.Atoi(strings.TrimSpace(s))
	if e != nil || n < 0 || n > 100000 {
		return 0
	}
	return n
}

// ---------- ID3v2 / MP3 ----------

func syncsafe(b []byte) int {
	if len(b) < 4 {
		return 0
	}
	return int(b[0]&0x7f)<<21 | int(b[1]&0x7f)<<14 | int(b[2]&0x7f)<<7 | int(b[3]&0x7f)
}

// parseID3v2 fills t from an ID3v2 tag and returns the number of bytes the tag
// occupies, so duration estimation can skip it.
func parseID3v2(b []byte, t *audioTag) int {
	if len(b) < 10 || string(b[:3]) != "ID3" {
		return 0
	}
	ver := b[3]
	flags := b[5]
	total := 10 + syncsafe(b[6:10])
	if total > len(b) || total < 10 {
		total = len(b)
	}
	body := b[10:total]
	if flags&0x40 != 0 && len(body) >= 4 {
		// Extended header: v2.3 uses a plain size, v2.4 uses a syncsafe size.
		skip := 0
		if ver >= 4 {
			skip = syncsafe(body[:4])
		} else {
			skip = int(binary.BigEndian.Uint32(body[:4])) + 4
		}
		if skip > 0 && skip < len(body) {
			body = body[skip:]
		}
	}
	for len(body) >= 6 {
		var id string
		var size int
		var header int
		if ver <= 2 {
			id = string(body[:3])
			size = int(body[3])<<16 | int(body[4])<<8 | int(body[5])
			header = 6
		} else {
			id = string(body[:4])
			if ver >= 4 {
				size = syncsafe(body[4:8])
			} else {
				size = int(binary.BigEndian.Uint32(body[4:8]))
			}
			header = 10
			if size < 0 {
				break
			}
		}
		if id == "\x00\x00\x00" || id == "\x00\x00\x00\x00" {
			break
		}
		if header+size > len(body) {
			size = len(body) - header
			if size < 0 {
				break
			}
		}
		payload := body[header : header+size]
		switch id {
		case "TIT2", "TT2":
			if len(payload) > 1 {
				t.Title = id3Text(payload[0], payload[1:])
			}
		case "TPE1", "TP1":
			if len(payload) > 1 {
				t.Artist = id3Text(payload[0], payload[1:])
			}
		case "TPE2", "TP2":
			if len(payload) > 1 {
				t.AlbumArtist = id3Text(payload[0], payload[1:])
			}
		case "TALB", "TAL":
			if len(payload) > 1 {
				t.Album = id3Text(payload[0], payload[1:])
			}
		case "TRCK", "TRK":
			if len(payload) > 1 {
				t.Track = parsePair(id3Text(payload[0], payload[1:]))
			}
		case "TPOS", "TPA":
			if len(payload) > 1 {
				t.Disc = parsePair(id3Text(payload[0], payload[1:]))
			}
		case "TYER", "TYE", "TDRC", "TDOR":
			if len(payload) > 1 {
				if y := parseYear(id3Text(payload[0], payload[1:])); y > 0 {
					t.Year = y
				}
			}
		case "TCON", "TCO":
			if len(payload) > 1 {
				t.Genres = splitTextValues(id3Text(payload[0], payload[1:]))
			}
		case "TLEN", "TLE":
			if len(payload) > 1 && t.Duration == 0 {
				if ms, e := strconv.Atoi(strings.TrimSpace(id3Text(payload[0], payload[1:]))); e == nil && ms > 0 {
					t.Duration = float64(ms) / 1000
				}
			}
		case "APIC", "PIC":
			parseAPIC(payload, t)
		}
		body = body[header+size:]
	}
	return total
}

func parseAPIC(b []byte, t *audioTag) {
	if len(b) < 4 {
		return
	}
	enc := b[0]
	i := 1
	mime := ""
	if len(b) > 4 && string(b[1:4]) == "PNG" || len(b) > 4 && string(b[1:4]) == "JPG" {
		// ID3v2.2 picture format is a three character code instead of a MIME type.
		code := strings.ToUpper(string(b[1:4]))
		if code == "PNG" {
			mime = "image/png"
		} else {
			mime = "image/jpeg"
		}
		i = 4
	} else {
		end := bytes.IndexByte(b[i:], 0)
		if end < 0 {
			return
		}
		mime = strings.ToLower(strings.TrimSpace(decodeLatin1(b[i : i+end])))
		i += end + 1
	}
	if i >= len(b) {
		return
	}
	i++ // picture type
	// Description is NUL terminated in the frame encoding.
	if enc == 1 || enc == 2 {
		for i+1 < len(b) {
			if b[i] == 0 && b[i+1] == 0 {
				i += 2
				break
			}
			i += 2
		}
	} else {
		end := bytes.IndexByte(b[i:], 0)
		if end < 0 {
			return
		}
		i += end + 1
	}
	if i >= len(b) {
		return
	}
	data := b[i:]
	if len(data) > 6<<20 {
		return
	}
	if mime == "" {
		mime = sniffImageMIME(data)
	}
	if !coverMIME(mime) {
		return
	}
	t.Picture = data
	t.PictureMIME = mime
}

func sniffImageMIME(b []byte) string {
	if len(b) > 3 && b[0] == 0xff && b[1] == 0xd8 {
		return "image/jpeg"
	}
	if len(b) > 8 && string(b[1:4]) == "PNG" {
		return "image/png"
	}
	if len(b) > 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP" {
		return "image/webp"
	}
	return ""
}

var mp3BitrateV1L3 = [15]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
var mp3BitrateV2L3 = [15]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
var mp3SampleRate = map[int][3]int{1: {44100, 48000, 32000}, 2: {22050, 24000, 16000}, 0: {11025, 12000, 8000}}

// parseMP3 also covers raw AAC/WMA/WavPack/APE by falling back to a filename
// derived duration estimate of zero; only MPEG audio yields a real duration.
func parseMP3(f *os.File, size int64, t *audioTag) {
	head := readAt(f, 0, 10)
	tagSize := int64(0)
	if len(head) == 10 && string(head[:3]) == "ID3" {
		total := 10 + syncsafe(head[6:10])
		full := readAt(f, 0, int64(total))
		parseID3v2(full, t)
		tagSize = int64(total)
	}
	if tagSize == 0 {
		// Some encoders write ID3v1 only; read it for title/artist/album.
		if tail := readAt(f, size-128, 128); len(tail) == 128 && string(tail[:3]) == "TAG" {
			if t.Title == "" {
				t.Title = strings.TrimRight(decodeLatin1(tail[3:33]), "\x00 ")
			}
			if t.Artist == "" {
				t.Artist = strings.TrimRight(decodeLatin1(tail[33:63]), "\x00 ")
			}
			if t.Album == "" {
				t.Album = strings.TrimRight(decodeLatin1(tail[63:93]), "\x00 ")
			}
			if t.Year == 0 {
				t.Year = parseYear(strings.TrimRight(decodeLatin1(tail[93:97]), "\x00 "))
			}
		}
	}
	if t.Duration > 0 {
		return
	}
	// Locate the first MPEG frame after the ID3v2 tag.
	window := readAt(f, tagSize, 64<<10)
	for i := 0; i+4 <= len(window); i++ {
		if window[i] != 0xFF || window[i+1]&0xE0 != 0xE0 {
			continue
		}
		br, sr, spf, ok := mp3Frame(window[i:])
		if !ok {
			continue
		}
		frame := window[i:]
		if frames := xingFrames(frame); frames > 0 {
			t.Duration = float64(frames) * float64(spf) / float64(sr)
			return
		}
		audio := size - tagSize - int64(i)
		if audio > 0 && br > 0 {
			t.Duration = float64(audio) * 8 / float64(br*1000)
		}
		return
	}
}

func mp3Frame(b []byte) (bitrate, sampleRate, samplesPerFrame int, ok bool) {
	if len(b) < 4 || b[0] != 0xFF || b[1]&0xE0 != 0xE0 {
		return 0, 0, 0, false
	}
	version := int(b[1]>>3) & 3 // 0=2.5, 2=2, 3=1
	layer := int(b[1]>>1) & 3   // 1=III
	if layer != 1 || version == 1 {
		return 0, 0, 0, false
	}
	brIndex := int(b[2] >> 4)
	srIndex := int(b[2]>>2) & 3
	if brIndex == 0 || brIndex == 15 || srIndex == 3 {
		return 0, 0, 0, false
	}
	rates, ok := mp3SampleRate[map[int]int{3: 1, 2: 2, 0: 0}[version]]
	if !ok {
		return 0, 0, 0, false
	}
	if version == 3 {
		return mp3BitrateV1L3[brIndex], rates[srIndex], 1152, true
	}
	return mp3BitrateV2L3[brIndex], rates[srIndex], 576, true
}

func xingFrames(frame []byte) int {
	for _, marker := range []string{"Xing", "Info"} {
		if i := bytes.Index(frame[:min(len(frame), 200)], []byte(marker)); i >= 0 && i+8 <= len(frame) {
			flags := binary.BigEndian.Uint32(frame[i+4:])
			if flags&1 != 0 {
				return int(binary.BigEndian.Uint32(frame[i+8:]))
			}
		}
	}
	if i := bytes.Index(frame[:min(len(frame), 200)], []byte("VBRI")); i >= 0 && i+18 <= len(frame) {
		return int(binary.BigEndian.Uint32(frame[i+14:]))
	}
	return 0
}

// ---------- FLAC ----------

func parseFLAC(f *os.File, size int64, t *audioTag) {
	if h := readAt(f, 0, 4); string(h) != "fLaC" {
		return
	}
	off := int64(4)
	sampleRate := 0
	for off < size {
		hdr := readAt(f, off, 4)
		if len(hdr) < 4 {
			return
		}
		last := hdr[0]&0x80 != 0
		blockType := hdr[0] & 0x7F
		length := int64(hdr[1])<<16 | int64(hdr[2])<<8 | int64(hdr[3])
		if length < 0 || off+4+length > size {
			return
		}
		body := readAt(f, off+4, length)
		switch blockType {
		case 0: // STREAMINFO
			if len(body) >= 18 {
				sr := int(body[10])<<12 | int(body[11])<<4 | int(body[12])>>4
				total := int64(body[13]&0x0F)<<32 | int64(binary.BigEndian.Uint32(body[14:18]))
				if sr > 0 && total > 0 {
					sampleRate = sr
					t.Duration = float64(total) / float64(sr)
				}
			}
		case 4: // VORBIS_COMMENT
			parseVorbisComment(body, t)
		case 6: // PICTURE
			parseFLACPicture(body, t)
		}
		off += 4 + length
		if last {
			return
		}
	}
	_ = sampleRate
}

func parseFLACPicture(b []byte, t *audioTag) {
	if len(b) < 8 {
		return
	}
	pos := 4 // picture type
	mimeLen := int(binary.BigEndian.Uint32(b[pos:]))
	pos += 4
	if pos+mimeLen > len(b) {
		return
	}
	mime := strings.ToLower(string(b[pos : pos+mimeLen]))
	pos += mimeLen
	if pos+4 > len(b) {
		return
	}
	descLen := int(binary.BigEndian.Uint32(b[pos:]))
	pos += 4 + descLen
	if pos+20 > len(b) {
		return
	}
	pos += 16 // width, height, depth, colors
	dataLen := int(binary.BigEndian.Uint32(b[pos:]))
	pos += 4
	if dataLen <= 0 || pos+dataLen > len(b) || dataLen > 6<<20 {
		return
	}
	if mime == "" {
		mime = sniffImageMIME(b[pos:])
	}
	if !coverMIME(mime) {
		return
	}
	t.Picture = b[pos : pos+dataLen]
	t.PictureMIME = mime
}

func parseVorbisComment(b []byte, t *audioTag) {
	if len(b) < 8 {
		return
	}
	vendorLen := int(binary.LittleEndian.Uint32(b))
	pos := 4 + vendorLen
	if pos+4 > len(b) {
		return
	}
	count := int(binary.LittleEndian.Uint32(b[pos:]))
	pos += 4
	for i := 0; i < count && pos+4 <= len(b); i++ {
		n := int(binary.LittleEndian.Uint32(b[pos:]))
		pos += 4
		if n <= 0 || pos+n > len(b) {
			return
		}
		entry := string(b[pos : pos+n])
		pos += n
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := strings.ToUpper(entry[:eq])
		value := strings.TrimSpace(entry[eq+1:])
		if value == "" {
			continue
		}
		switch key {
		case "TITLE":
			if t.Title == "" {
				t.Title = value
			}
		case "ARTIST":
			if t.Artist == "" {
				t.Artist = value
			} else if !strings.Contains(t.Artist, value) {
				t.Artist += " / " + value
			}
		case "ALBUMARTIST", "ALBUM ARTIST":
			if t.AlbumArtist == "" {
				t.AlbumArtist = value
			}
		case "ALBUM":
			if t.Album == "" {
				t.Album = value
			}
		case "TRACKNUMBER":
			if t.Track == 0 {
				t.Track = parsePair(value)
			}
		case "DISCNUMBER":
			if t.Disc == 0 {
				t.Disc = parsePair(value)
			}
		case "DATE", "YEAR":
			if t.Year == 0 {
				t.Year = parseYear(value)
			}
		case "GENRE":
			t.Genres = append(t.Genres, splitTextValues(value)...)
		}
	}
}

// ---------- MP4 / M4A ----------

func parseMP4(f *os.File, size int64, t *audioTag) {
	moov, ok := mp4Find(f, 0, size, "moov", 0)
	if !ok {
		return
	}
	if mvhd, ok := mp4Find(f, moov.body, moov.end, "mvhd", 0); ok {
		b := readAt(f, mvhd.body, min64(32, mvhd.end-mvhd.body))
		if len(b) >= 20 {
			if b[0] == 1 && len(b) >= 32 {
				scale := binary.BigEndian.Uint32(b[20:])
				dur := binary.BigEndian.Uint64(b[24:])
				if scale > 0 {
					t.Duration = float64(dur) / float64(scale)
				}
			} else {
				scale := binary.BigEndian.Uint32(b[12:])
				dur := binary.BigEndian.Uint32(b[16:])
				if scale > 0 {
					t.Duration = float64(dur) / float64(scale)
				}
			}
		}
	}
	udta, ok := mp4Find(f, moov.body, moov.end, "udta", 0)
	if !ok {
		return
	}
	meta, ok := mp4Find(f, udta.body, udta.end, "meta", 0)
	if !ok {
		return
	}
	ilst, ok := mp4Find(f, meta.body+4, meta.end, "ilst", 0)
	if !ok {
		return
	}
	for _, key := range []string{"\xa9nam", "\xa9ART", "aART", "\xa9alb", "trkn", "disk", "\xa9day", "\xa9gen", "gnre", "covr"} {
		atom, ok := mp4Find(f, ilst.body, ilst.end, key, 0)
		if !ok {
			continue
		}
		data, ok := mp4Find(f, atom.body, atom.end, "data", 0)
		if !ok {
			continue
		}
		body := readAt(f, data.body, min64(8<<20, data.end-data.body))
		if len(body) < 8 {
			continue
		}
		value := body[8:]
		switch key {
		case "\xa9nam":
			if t.Title == "" {
				t.Title = strings.TrimSpace(string(value))
			}
		case "\xa9ART":
			if t.Artist == "" {
				t.Artist = strings.TrimSpace(string(value))
			}
		case "aART":
			if t.AlbumArtist == "" {
				t.AlbumArtist = strings.TrimSpace(string(value))
			}
		case "\xa9alb":
			if t.Album == "" {
				t.Album = strings.TrimSpace(string(value))
			}
		case "\xa9day":
			if t.Year == 0 {
				t.Year = parseYear(string(value))
			}
		case "\xa9gen":
			t.Genres = append(t.Genres, splitTextValues(string(value))...)
		case "gnre":
			if len(value) >= 2 && t.Genres == nil {
				if name := mp4GenreName(int(binary.BigEndian.Uint16(value))); name != "" {
					t.Genres = []string{name}
				}
			}
		case "trkn":
			if len(value) >= 4 && t.Track == 0 {
				t.Track = int(binary.BigEndian.Uint16(value[2:]))
			}
		case "disk":
			if len(value) >= 4 && t.Disc == 0 {
				t.Disc = int(binary.BigEndian.Uint16(value[2:]))
			}
		case "covr":
			if len(value) > 0 && len(value) <= 6<<20 {
				mime := sniffImageMIME(value)
				if coverMIME(mime) {
					t.Picture = value
					t.PictureMIME = mime
				}
			}
		}
	}
}

func mp4GenreName(id int) string {
	if id < 1 || id > len(mp4Genres) {
		return ""
	}
	return mp4Genres[id-1]
}

// Trimmed ID3v1 genre list; enough for the common cases.
var mp4Genres = strings.Split("Blues,Classic Rock,Country,Dance,Disco,Funk,Grunge,Hip-Hop,Jazz,Metal,New Age,Oldies,Other,Pop,R&B,Rap,Reggae,Rock,Techno,Industrial,Alternative,Ska,Death Metal,Pranks,Soundtrack,Euro-Techno,Ambient,Trip-Hop,Vocal,Jazz+Funk,Fusion,Trance,Classical,Instrumental,Acid,House,Game,Sound Clip,Gospel,Noise,Alternative Rock,Bass,Meditative,Soul,Punk,Space,Meditative,Instrumental Rock,Ethnic,Gothic,Darkwave,Techno-Industrial,Electronic,Pop-Folk,Eurodance,Dream,Southern Rock,Comedy,Cult,Gangsta,Top 40,Christian Rap,Pop/Funk,Jungle,Industrial,Hardcore,Pop Rock,Folk Rock,Folk,National Folk,Swing,Fast Fusion,Bebop,Latin,Revival,Celtic,Bluegrass,Avantgarde,Gothic Rock,Progressive Rock,Psychedelic Rock,Symphonic Rock,Slow Rock,Big Band,Chorus,Easy Listening,Acoustic,Humour,Speech,Chanson,Opera,Chamber Music,Sonata,Symphony,Booty Bass,Primus,Porn Groove,Satire,Slow Jam,Club,Tango,Samba,Folklore,Ballad,Power Ballad,Rhythmic Soul,Freestyle,Duet,Punk Rock,Drum Solo,A Cappella,Euro-House,Dance Hall", ",")

type mp4Atom struct {
	start, body, end int64
}

// mp4Find walks sibling atoms in [from,to) and returns the first match.
func mp4Find(f *os.File, from, to int64, name string, depth int) (mp4Atom, bool) {
	if depth > 6 {
		return mp4Atom{}, false
	}
	for off := from; off+8 <= to; {
		hdr := readAt(f, off, 16)
		if len(hdr) < 8 {
			return mp4Atom{}, false
		}
		size := int64(binary.BigEndian.Uint32(hdr[:4]))
		kind := string(hdr[4:8])
		body := off + 8
		if size == 1 && len(hdr) >= 16 {
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			body = off + 16
		} else if size == 0 {
			size = to - off
		}
		if size < 8 || off+size > to {
			return mp4Atom{}, false
		}
		if kind == name {
			return mp4Atom{off, body, off + size}, true
		}
		off += size
	}
	return mp4Atom{}, false
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// ---------- OGG / Vorbis / Opus ----------

func parseOgg(f *os.File, size int64, t *audioTag) {
	head := readAt(f, 0, 64<<10)
	if len(head) < 28 || string(head[:4]) != "OggS" {
		return
	}
	sampleRate := 0
	preSkip := 0
	packet := oggFirstPacket(head)
	if len(packet) >= 16 && string(packet[:7]) == "\x01vorbis" {
		sampleRate = int(binary.LittleEndian.Uint32(packet[12:]))
	} else if len(packet) >= 19 && string(packet[:8]) == "OpusHead" {
		sampleRate = 48000
		preSkip = int(binary.LittleEndian.Uint16(packet[10:]))
	}
	if sampleRate == 0 {
		return
	}
	// The comment packet follows the identification packet in the same stream.
	if i := bytes.Index(head, []byte("\x03vorbis")); i >= 0 {
		parseVorbisComment(head[i+7:], t)
	} else if i := bytes.Index(head, []byte("OpusTags")); i >= 0 {
		parseVorbisComment(head[i+8:], t)
	}
	if tail := readAt(f, size-64<<10, 64<<10); len(tail) > 0 {
		if i := bytes.LastIndex(tail, []byte("OggS")); i >= 0 && i+14 <= len(tail) {
			granule := int64(binary.LittleEndian.Uint64(tail[i+6:]))
			if granule > 0 {
				t.Duration = float64(granule-int64(preSkip)) / float64(sampleRate)
			}
		}
	}
}

// oggFirstPacket returns the payload of the first packet in the first page.
func oggFirstPacket(b []byte) []byte {
	if len(b) < 27 || string(b[:4]) != "OggS" {
		return nil
	}
	segments := int(b[26])
	if len(b) < 27+segments {
		return nil
	}
	n := 0
	for i := 0; i < segments; i++ {
		n += int(b[27+i])
		if b[27+i] < 255 {
			break
		}
	}
	start := 27 + segments
	if start+n > len(b) {
		return nil
	}
	return b[start : start+n]
}

// ---------- WAV ----------

func parseWAV(f *os.File, size int64, t *audioTag) {
	head := readAt(f, 0, 12)
	if len(head) < 12 || string(head[:4]) != "RIFF" || string(head[8:12]) != "WAVE" {
		return
	}
	byteRate := 0
	dataSize := int64(0)
	for off := int64(12); off+8 <= size; {
		hdr := readAt(f, off, 8)
		if len(hdr) < 8 {
			return
		}
		kind := string(hdr[:4])
		n := int64(binary.LittleEndian.Uint32(hdr[4:]))
		body := off + 8
		if n < 0 || body+n > size {
			n = size - body
		}
		switch kind {
		case "fmt ":
			b := readAt(f, body, min64(16, n))
			if len(b) >= 16 {
				byteRate = int(binary.LittleEndian.Uint32(b[8:]))
			}
		case "data":
			dataSize = n
		case "id3 ", "ID3 ":
			parseID3v2(readAt(f, body, min64(n, 1<<20)), t)
		case "LIST":
			b := readAt(f, body, min64(n, 1<<20))
			if len(b) > 4 && string(b[:4]) == "INFO" {
				parseRIFFInfo(b[4:], t)
			}
		}
		off = body + n
		if n%2 == 1 {
			off++
		}
	}
	if byteRate > 0 && dataSize > 0 {
		t.Duration = float64(dataSize) / float64(byteRate)
	}
}

func parseRIFFInfo(b []byte, t *audioTag) {
	for len(b) >= 8 {
		kind := string(b[:4])
		n := int(binary.LittleEndian.Uint32(b[4:]))
		if n < 0 || 8+n > len(b) {
			return
		}
		value := strings.TrimRight(decodeLatin1(b[8:8+n]), "\x00 ")
		switch kind {
		case "INAM":
			if t.Title == "" {
				t.Title = value
			}
		case "IART":
			if t.Artist == "" {
				t.Artist = value
			}
		case "IPRD":
			if t.Album == "" {
				t.Album = value
			}
		case "IGNR":
			if len(t.Genres) == 0 {
				t.Genres = splitTextValues(value)
			}
		case "ICRD":
			if t.Year == 0 {
				t.Year = parseYear(value)
			}
		}
		b = b[8+n:]
		if n%2 == 1 && len(b) > 0 {
			b = b[1:]
		}
	}
}

// ---------- AIFF ----------

func parseAIFF(f *os.File, size int64, t *audioTag) {
	head := readAt(f, 0, 12)
	if len(head) < 12 || string(head[:4]) != "FORM" || (string(head[8:12]) != "AIFF" && string(head[8:12]) != "AIFC") {
		return
	}
	frames, sampleRate := int64(0), 0.0
	for off := int64(12); off+8 <= size; {
		hdr := readAt(f, off, 8)
		if len(hdr) < 8 {
			return
		}
		kind := string(hdr[:4])
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		body := off + 8
		if n < 0 || body+n > size {
			n = size - body
		}
		if kind == "COMM" {
			if b := readAt(f, body, min64(18, n)); len(b) >= 18 {
				frames = int64(binary.BigEndian.Uint32(b[2:]))
				sampleRate = float64(decodeFloat80(b[8:18]))
			}
		} else if kind == "ID3 " {
			parseID3v2(readAt(f, body, min64(n, 1<<20)), t)
		}
		off = body + n
		if n%2 == 1 {
			off++
		}
	}
	if sampleRate > 0 && frames > 0 {
		t.Duration = float64(frames) / sampleRate
	}
}

// decodeFloat80 converts an 80-bit IEEE 754 extended value (AIFF sample rate).
func decodeFloat80(b []byte) float64 {
	if len(b) < 10 {
		return 0
	}
	exponent := int(binary.BigEndian.Uint16(b[:2]) & 0x7FFF)
	mantissa := binary.BigEndian.Uint64(b[2:10])
	if exponent == 0 && mantissa == 0 {
		return 0
	}
	value := float64(mantissa) * pow2(exponent-16383-63)
	if b[0]&0x80 != 0 {
		return -value
	}
	return value
}

func pow2(n int) float64 {
	v := 1.0
	if n >= 0 {
		for i := 0; i < n; i++ {
			v *= 2
		}
		return v
	}
	for i := 0; i < -n; i++ {
		v /= 2
	}
	return v
}

// parseMusicName derives artist/title from a file name when tags are absent.
func parseMusicName(name string) (title, artist string) {
	base := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	base = strings.TrimSpace(strings.ReplaceAll(base, "_", " "))
	// Strip a leading track number: "01 ", "01.", "01 - ", "1-02 ".
	trimmed := base
	for i := 0; i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9'; i++ {
		if i == len(trimmed)-1 || trimmed[i+1] == ' ' || trimmed[i+1] == '.' || trimmed[i+1] == '-' || trimmed[i+1] == '_' {
			trimmed = strings.TrimLeft(trimmed[i+1:], " .-_")
			break
		}
	}
	if trimmed != "" {
		base = trimmed
	}
	if i := strings.Index(base, " - "); i > 0 {
		return strings.TrimSpace(base[i+3:]), strings.TrimSpace(base[:i])
	}
	return base, ""
}
