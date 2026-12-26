package netease

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"time"

	ncmrecognize "github.com/XiaoMengXinX/NeteaseCloudMusic-Audio-Recognize-Reverse"
	"github.com/kazzmir/opus-go/ogg"
	"github.com/liuran001/MusicBot-Go/bot/recognize"
)

const (
	// recognizeDecodeSeconds bounds how much audio is decoded. The match API
	// uses at most 16 seconds; the extra second is resampling margin. Decoding
	// a whole upload would cost time and memory linear in its duration.
	recognizeDecodeSeconds = 17
	// recognizeFallbackRate is the sample rate requested from ffmpeg. It is an
	// exact multiple of the 8kHz fingerprint rate, so no interpolation occurs.
	recognizeFallbackRate = 48000

	// recognizeFormats limits ffmpeg to plain audio containers, so an upload
	// cannot pose as a playlist that makes it open other files.
	recognizeFormats = "aac,aiff,ape,asf,flac,matroska,mov,mp3,ogg,wav"

	recognizeHTTPTimeout   = 30 * time.Second
	recognizeDecodeTimeout = 30 * time.Second
)

// recognizeOffsets are the positions, in seconds, tried in turn. A full track
// may open with silence or an intro too sparse to match.
var recognizeOffsets = []int{0, 30}

// Recognizer identifies songs through the NetEase Cloud Music audio-match API.
// Ogg Opus and MP3 are decoded in-process in pure Go; ffmpeg is only used for
// anything else, such as M4A voice messages.
type Recognizer struct {
	client *ncmrecognize.Client
}

func NewRecognizer() *Recognizer {
	return &Recognizer{
		client: &ncmrecognize.Client{HTTP: &http.Client{Timeout: recognizeHTTPTimeout}},
	}
}

// Start implements recognize.Service. The recognizer holds no resources.
func (r *Recognizer) Start(context.Context) error { return nil }

// Stop implements recognize.Service.
func (r *Recognizer) Stop() error { return nil }

func (r *Recognizer) Recognize(ctx context.Context, audioData []byte) (*recognize.Result, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("recognizer not configured")
	}
	if len(audioData) == 0 {
		return nil, errors.New("recognize: empty audio data")
	}

	for _, offset := range recognizeOffsets {
		result, err := r.recognizeAt(ctx, audioData, offset)
		if errors.Is(err, errNoAudio) {
			break
		}
		if !errors.Is(err, recognize.ErrNoMatch) {
			return result, err
		}
	}
	return nil, recognize.ErrNoMatch
}

// recognizeAt matches the clip starting offset seconds into the recording.
func (r *Recognizer) recognizeAt(ctx context.Context, audioData []byte, offset int) (*recognize.Result, error) {
	audio, err := decodeAudio(ctx, audioData, offset)
	if err != nil {
		return nil, err
	}
	// Zero offset and length select all available audio, adapted to a clip
	// length the API accepts.
	fingerprint, info, err := ncmrecognize.FingerprintAdaptive(ctx, audio.PCM, audio.SampleRate, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("recognize: fingerprint: %w", err)
	}
	resp, err := r.client.MatchDuration(ctx, fingerprint, info.Duration)
	if err != nil {
		return nil, fmt.Errorf("recognize: audio-match: %w", err)
	}
	songID, err := firstMatch(resp)
	if err != nil {
		return nil, err
	}
	return &recognize.Result{
		Platform: "netease",
		TrackID:  strconv.FormatInt(songID, 10),
		URL:      fmt.Sprintf("https://music.163.com/song/%d", songID),
	}, nil
}

// firstMatch returns the ID of the best match in an audio-match response.
func firstMatch(resp *ncmrecognize.Response) (int64, error) {
	if resp.Code != http.StatusOK {
		return 0, fmt.Errorf("recognize: audio-match returned code %d", resp.Code)
	}
	var data struct {
		Result []struct {
			Song struct {
				ID int64 `json:"id"`
			} `json:"song"`
		} `json:"result"`
	}
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &data); err != nil {
			return 0, fmt.Errorf("recognize: parse audio-match response: %w", err)
		}
	}
	if len(data.Result) == 0 || data.Result[0].Song.ID == 0 {
		return 0, recognize.ErrNoMatch
	}
	return data.Result[0].Song.ID, nil
}

// errNoAudio reports that there is too little audio at the requested offset.
var errNoAudio = errors.New("no audio at this offset")

// decodeAudio decodes the clip starting at offset seconds, preferring the native
// decoders and falling back to ffmpeg for input they cannot safely handle.
func decodeAudio(ctx context.Context, audioData []byte, offset int) (*ncmrecognize.Audio, error) {
	audio, nativeErr := decodeNative(audioData, offset)
	if nativeErr != nil {
		var err error
		if audio, err = decodeFFmpeg(ctx, audioData, offset); err != nil {
			return nil, fmt.Errorf("recognize: decode audio: %w", errors.Join(nativeErr, err))
		}
	}
	// The match API never recognizes less than a second and a half.
	if len(audio.PCM) < audio.SampleRate*3/2 {
		return nil, fmt.Errorf("recognize: %w", errNoAudio)
	}
	return audio, nil
}

// decodeNative runs the pure-Go decoders. The input is an arbitrary user
// upload, so a decoder panic on malformed data is reported as an error.
func decodeNative(audioData []byte, offset int) (audio *ncmrecognize.Audio, err error) {
	defer func() {
		if p := recover(); p != nil {
			audio, err = nil, fmt.Errorf("native decoder panicked: %v", p)
		}
	}()
	if err := checkNativeInput(audioData); err != nil {
		return nil, err
	}
	audio, err = ncmrecognize.DecodeLimit(audioData, float64(offset+recognizeDecodeSeconds))
	if err != nil {
		return nil, err
	}
	if len(audio.PCM) == 0 {
		return nil, errors.New("native decoder returned no audio")
	}
	audio.PCM = audio.PCM[min(offset*audio.SampleRate, len(audio.PCM)):]
	return audio, nil
}

// checkNativeInput admits only Ogg Opus and MP3 input whose headers are
// consistent with its size. The native decoders allocate whatever a header
// claims, and running out of memory kills the process instead of panicking, so
// a forged header must be caught first. WAV, FLAC and Vorbis are left to ffmpeg.
func checkNativeInput(data []byte) error {
	switch {
	case bytes.HasPrefix(data, []byte("OggS")):
		if !bytes.Contains(data[:min(len(data), 128)], []byte("OpusHead")) {
			return errors.New("ogg stream is not opus")
		}
		return checkOpusTags(data)
	case bytes.HasPrefix(data, []byte("ID3")):
		if len(data) < 10 {
			return errors.New("truncated ID3 tag")
		}
		// Combined the way the decoder does it, without masking the high bits.
		size := uint32(data[6])<<21 | uint32(data[7])<<14 | uint32(data[8])<<7 | uint32(data[9])
		if uint64(size) > uint64(len(data)) {
			return errors.New("ID3 tag exceeds the file")
		}
		return nil
	case len(data) > 3 && data[0] == 0xff && data[1]&0xe0 == 0xe0:
		return nil
	}
	return errors.New("no native decoder for this format")
}

// checkOpusTags verifies that the comment count in the OpusTags packet fits in
// that packet; every comment takes at least its 4-byte length.
func checkOpusTags(data []byte) error {
	packets := ogg.NewPacketReader(bytes.NewReader(data))
	if _, err := packets.ReadPacket(); err != nil {
		return fmt.Errorf("read opus header: %w", err)
	}
	tags, err := packets.ReadPacket()
	if err != nil {
		return fmt.Errorf("read opus tags: %w", err)
	}
	const vendorOffset = 12 // magic and vendor length
	b := tags.Data
	if len(b) < vendorOffset {
		return errors.New("truncated opus tags")
	}
	countOffset := vendorOffset + uint64(binary.LittleEndian.Uint32(b[8:]))
	if countOffset+4 > uint64(len(b)) {
		return errors.New("truncated opus tags")
	}
	count := uint64(binary.LittleEndian.Uint32(b[countOffset:]))
	if count > (uint64(len(b))-countOffset-4)/4 {
		return errors.New("opus comment count exceeds the packet")
	}
	return nil
}

func decodeFFmpeg(ctx context.Context, audioData []byte, offset int) (*ncmrecognize.Audio, error) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, fmt.Errorf("ffmpeg not found: %w", err)
	}

	// A seekable file is required: M4A files often keep their index at the end.
	input, err := os.CreateTemp("", "musicbot-recognize-*")
	if err != nil {
		return nil, fmt.Errorf("stage audio: %w", err)
	}
	defer func() { _ = os.Remove(input.Name()) }()
	_, err = input.Write(audioData)
	if err := errors.Join(err, input.Close()); err != nil {
		return nil, fmt.Errorf("stage audio: %w", err)
	}

	decodeCtx, cancel := context.WithTimeout(ctx, recognizeDecodeTimeout)
	defer cancel()

	cmd := exec.CommandContext(decodeCtx, ffmpegPath,
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-protocol_whitelist", "file",
		"-format_whitelist", recognizeFormats,
		"-ss", strconv.Itoa(offset),
		"-i", input.Name(),
		"-vn",
		"-t", strconv.Itoa(recognizeDecodeSeconds),
		"-ac", "1",
		"-ar", strconv.Itoa(recognizeFallbackRate),
		"-f", "f32le",
		"pipe:1",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg decode failed: %w (%s)", err, bytes.TrimSpace(stderr.Bytes()))
	}

	raw := stdout.Bytes()
	pcm := make([]float32, len(raw)/4)
	for i := range pcm {
		pcm[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return &ncmrecognize.Audio{PCM: pcm, SampleRate: recognizeFallbackRate}, nil
}
