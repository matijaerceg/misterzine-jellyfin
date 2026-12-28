package ui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"plexcrt/internal/jellyfin"
)

// Direct-stream eligibility: whether a source the server would send as stored
// is one the H.264 core can certainly play in real time. The decision uses the
// probed metadata Jellyfin returns with PlaybackInfo, the core's own limits
// and the user's bitrate setting: a source above the chosen cap is transcoded
// to it, as the cap is there for a link that cannot carry more.
//
// Jellyfin's metadata cannot say CAVLC or CABAC, MBAFF or PAFF; jfplay checks
// the SPS/PPS before the first picture (--direct) and the app falls back to a
// transcode when it says no. Values the server does not know are therefore
// not held against a source; only known out-of-range values are.
//
// The thresholds are first estimates and will be tuned on hardware.
const (
	// directMaxKbpsHD is the highest average bitrate accepted for a direct
	// stream wider than directSDWidth (720p class). The core sustains about
	// 8 Mbit/s at 720p; the margin covers peaks above the average.
	directMaxKbpsHD = 6000
	// directMaxKbpsSD is the cap for directSDWidth wide and narrower.
	directMaxKbpsSD = 8000
	// directSDWidth is the widest picture the core decodes at 60 frames/s.
	directSDWidth = 854
	// Match the worker: at most 80 blocks wide and 4,096 16x16 blocks per picture
	// (what one of the core's 2 MiB picture stores holds; 3,600 before the core
	// accepted Quick Sync's 1280x736 coding of 720p). Cropped dimensions are
	// rounded up; jfplay checks the actual SPS before decoding.
	directMaxWidth, directMaxBlocks = 1280, 4096
	directMaxBlockRate              = 108000
	// directMaxFPSSD / directMaxFPSHD are the frame-rate limits for the two
	// size classes; directFPSSlack absorbs 29.97-style rounding in metadata.
	directMaxFPSSD, directMaxFPSHD, directFPSSlack = 60.0, 30.0, 0.5
	// directMaxLevel is H.264 level 4.1, as Jellyfin reports it (41).
	directMaxLevel = 41
	// directProbeBitrate is the MaxStreamingBitrate sent when asking whether
	// a source can stream as stored: high enough that the server never
	// rejects direct play for bitrate, which this client decides itself.
	directProbeBitrate = 120_000_000
)

// directEligible reports whether src may be streamed untranscoded under a
// video cap in kbit/s (the user's setting; 0 for none), and why not when it
// may not.
func directEligible(src jellyfin.MediaSource, capKbps int) (bool, string) {
	var video *jellyfin.MediaStream
	for i := range src.MediaStreams {
		if strings.EqualFold(src.MediaStreams[i].Type, "Video") {
			video = &src.MediaStreams[i]
			break
		}
	}
	if video == nil {
		// No probe data: trust the server's profile match; jfplay's check
		// and the fallback still protect playback.
		return true, ""
	}
	if video.Codec != "" && !strings.EqualFold(video.Codec, "h264") {
		return false, "codec " + video.Codec
	}
	if p := strings.ToLower(strings.TrimSpace(video.Profile)); p != "" && p != "high" && p != "main" {
		return false, "profile " + video.Profile
	}
	level := video.Level
	if level > 0 && level < 10 { // some servers report 4.1 instead of 41
		level *= 10
	}
	if level > directMaxLevel+0.01 {
		return false, fmt.Sprintf("level %g", video.Level)
	}
	if video.BitDepth != 0 && video.BitDepth != 8 {
		return false, fmt.Sprintf("bit depth %d", video.BitDepth)
	}
	blocks := ((int64(video.Width) + 15) / 16) * ((int64(video.Height) + 15) / 16)
	if video.Width > directMaxWidth || blocks > directMaxBlocks {
		return false, fmt.Sprintf("size %dx%d", video.Width, video.Height)
	}
	hd := video.Width > directSDWidth
	fps := video.RealFrameRate
	if fps <= 0 {
		fps = video.AverageFrameRate
	}
	maxFPS, maxKbps := directMaxFPSSD, directMaxKbpsSD
	if hd {
		maxFPS, maxKbps = directMaxFPSHD, directMaxKbpsHD
	}
	if fps > maxFPS+directFPSSlack {
		return false, fmt.Sprintf("%.3g frames/s at %d wide", fps, video.Width)
	}
	if float64(blocks)*fps > directMaxBlockRate*1.01 {
		return false, fmt.Sprintf("picture block rate %.0f exceeds %d", float64(blocks)*fps, directMaxBlockRate)
	}
	bitrate := video.BitRate
	if bitrate <= 0 {
		bitrate = src.Bitrate // the container's total: a conservative stand-in
	}
	if bitrate > maxKbps*1000 {
		return false, fmt.Sprintf("bitrate %d kbit/s above %d", bitrate/1000, maxKbps)
	}
	if capKbps > 0 && bitrate > capKbps*1000 {
		return false, fmt.Sprintf("bitrate %d kbit/s above the %d chosen", bitrate/1000, capKbps)
	}
	return true, ""
}

// workerNeedsTranscode reports whether a jfplay exit status asks for the same
// item to be played again as a server transcode.
func workerNeedsTranscode(code int) bool {
	return code == workerExitNeedsTranscode || code == workerExitRefused || code == workerExitTooLarge
}

// jfplay exit codes the app acts on (arm/jfplay.md).
const (
	// workerExitOpenFailed: the stream could not be opened. A patron's
	// server closed the small transcode's first connection without a byte
	// while it was still tearing down the transcoder the core showed no
	// picture of, so the app opens it once more (smallOpenRetryLocked).
	workerExitCore           = 3 // the core is unavailable or ownership was lost
	workerExitOpenFailed     = 4
	workerExitRefused        = 5 // the core refused the stream
	workerExitNeedsTranscode = 7 // the pre-check or the watchdog said transcode
	workerExitOpenTimeout    = 8 // the stream sent nothing while it was being opened
	// workerExitNoPicture: the core decoded pictures but showed none. A
	// patron's 1280x720 Intel hardware transcodes did this while the same
	// server's 854x480 ones played, so the app retries at that size once
	// (noPictureFallbackLocked).
	workerExitNoPicture = 9
	// workerExitTooLarge: the core is dropping the pictures as larger than
	// it decodes, which it shows nowhere but a counter jfplay watches. A
	// direct stream is replaced by a transcode (fallbackLocked) and a
	// transcode by the small one (noPictureFallbackLocked): an Intel hardware
	// encoder codes 1280x720 as 1280x736, above an older core's bound.
	workerExitTooLarge = 10
)

// A transcode started at an offset is given openTimeout to send its first
// bytes; a server that takes the request and sends nothing (a seek its
// hardware decoder never finishes) ends playback then (workerExitError)
// rather than at the socket's own limit (60 s), which stays for the rest.
const openTimeout = 20 * time.Second

// noPictureRestartDelay is how long the app waits before it asks for the
// small transcode, and again before it opens that once more: the server
// replaces the session's transcoder on the new decision, and a patron's
// server answered a request made 200 ms after the old worker was killed by
// closing the connection with no bytes, its hardware transcoder most likely
// still being torn down.
const noPictureRestartDelay = 1500 * time.Millisecond

// noPictureOpenRetryWindow is how soon after its start a small transcode's
// worker must fail to open (jfplay exit 4) for the app to open it once more:
// a failure later than that is not the server still busy with the old
// transcoder.
const noPictureOpenRetryWindow = 15 * time.Second

// noPictureSleep waits before a small transcode starts; tests replace it.
var noPictureSleep = time.Sleep

// playbackInfo asks Jellyfin how to play the session's item. Unless a
// transcode is already required (a subtitle to burn in, or force), the first
// request lets the server offer the file as stored, with a bitrate cap no
// direct-eligible file exceeds; the client then applies the core's limits and
// the user's cap (directEligible). A transcode is always requested with the
// user's bitrate setting, so a second request follows when the first answer
// was a transcode at the probe's cap or an ineligible direct stream. small
// asks for a transcode of at most 854x480 (noPictureFallbackLocked), which is
// always a transcode.
func (s *Session) playbackInfo(ctx context.Context, kbps, offset int, audio, subtitle string, force, small bool) (*jellyfin.PlaybackInfo, error) {
	if small {
		force = true
	}
	s.logf("playback request: offset=%d s cap=%d kbit/s force_transcode=%t small_transcode=%t", offset, kbps, force, small)
	req := jellyfin.PlaybackRequest{StartSeconds: float64(offset), AudioStream: audio, SubtitleStream: subtitle, MediaSourceID: s.item.SourceID, AlwaysBurnInSubtitleWhenTranscoding: subtitle != "-1"}
	key := audio + "|" + subtitle
	s.mu.Lock()
	known := s.probedTranscode == key
	s.mu.Unlock()
	// A restart (a seek) skips the probe when the server already chose a
	// transcode for these tracks: the answer would be the same.
	if subtitle == "-1" && !force && !known {
		probe := req
		profile, err := directProbeProfileJSON()
		if err != nil {
			return nil, err
		}
		probe.DeviceProfile, probe.MaxStreamingBitrate = profile, directProbeBitrate
		decisionStart := time.Now()
		info, err := s.client().PlaybackInfo(ctx, s.item.ID, probe)
		s.logf("playback decision: stage=probe elapsed_ms=%d success=%t", time.Since(decisionStart).Milliseconds(), err == nil)
		if err != nil {
			return nil, err
		}
		if len(info.MediaSources) == 0 {
			return nil, fmt.Errorf("Jellyfin offered no playable media source")
		}
		src := info.MediaSources[0]
		ok, why := directEligible(src, kbps)
		if ok && src.TranscodingURL != "" && needsStereoConversion(src, audio) {
			// Preserve the client-validated original video. The worker still
			// checks its SPS and can fall back to a bounded video transcode.
			u, err := url.Parse(src.TranscodingURL)
			if err != nil {
				return nil, fmt.Errorf("invalid stereo stream URL")
			}
			q := u.Query()
			for name, value := range map[string]string{"VideoCodec": "copy", "AudioCodec": "aac", "AudioChannels": "2", "MaxAudioChannels": "2", "AllowAudioStreamCopy": "false"} {
				for key := range q {
					if strings.EqualFold(key, name) {
						q.Del(key)
					}
				}
				q.Set(name, value)
			}
			u.RawQuery = q.Encode()
			info.MediaSources[0].TranscodingURL = u.String()
			info.MediaSources[0].VideoCopy = true
			s.logf("audio-only conversion: original video, server stereo AAC")
			return info, nil
		}
		if ok && (src.SupportsDirectPlay || src.SupportsDirectStream) && src.TranscodingURL == "" {
			if needsStereoConversion(src, audio) {
				return nil, fmt.Errorf("Jellyfin did not offer stereo audio conversion; check this user's transcoding permissions")
			}
			if interlacedVideo(src) {
				s.logf("direct stream is interlaced; jfplay checks for MBAFF before playing")
			}
			return info, nil
		}
		if !ok {
			s.logf("direct stream not eligible (%s); requesting a transcode", why)
		}
		s.mu.Lock()
		s.probedTranscode = key
		s.mu.Unlock()
	}
	profile, err := DeviceProfileJSON(kbps, small)
	if err != nil {
		return nil, err
	}
	req.DeviceProfile, req.MaxStreamingBitrate, req.ForceTranscode = profile, playbackDeviceProfile(kbps, small).MaxStreamingBitrate, true
	decisionStart := time.Now()
	info, err := s.client().PlaybackInfo(ctx, s.item.ID, req)
	s.logf("playback decision: stage=transcode elapsed_ms=%d success=%t", time.Since(decisionStart).Milliseconds(), err == nil)
	if err != nil {
		return nil, err
	}
	if len(info.MediaSources) == 0 {
		return nil, fmt.Errorf("Jellyfin offered no playable media source")
	}
	// HLS may still copy the video even with direct delivery disabled.
	// A video transcode must both re-encode and normalize picture timing;
	// otherwise a variable-rate source can come back with the same problem.
	for i := range info.MediaSources {
		src := &info.MediaSources[i]
		if src.TranscodingURL == "" {
			continue
		}
		u, err := url.Parse(src.TranscodingURL)
		if err != nil {
			return nil, fmt.Errorf("invalid video transcode URL")
		}
		rate := transcodeFrameRate(src.MediaStreams, s.item.SourceStreams)
		q := u.Query()
		for key := range q {
			if strings.EqualFold(key, "VideoCodec") || strings.EqualFold(key, "AllowVideoStreamCopy") || strings.EqualFold(key, "Framerate") {
				q.Del(key)
			}
		}
		q.Set("VideoCodec", "h264")
		q.Set("AllowVideoStreamCopy", "false")
		q.Set("Framerate", strconv.FormatFloat(rate, 'f', 6, 64))
		u.RawQuery = q.Encode()
		src.TranscodingURL = u.String()
		src.VideoCopy = false
	}
	return info, nil
}

// Keep a known source rate within the decoder's output budget. A fixed-rate
// conversion preserves source timestamps by repeating/dropping pictures, not
// by changing the movie's speed. Missing or nonsensical metadata uses 30 fps.
func transcodeFrameRate(streams, original []jellyfin.MediaStream) float64 {
	for _, list := range [][]jellyfin.MediaStream{original, streams} {
		for _, st := range list {
			if !strings.EqualFold(st.Type, "Video") {
				continue
			}
			rate := st.RealFrameRate
			if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
				rate = st.AverageFrameRate
			}
			if rate < 10 || rate > 120 || math.IsNaN(rate) || math.IsInf(rate, 0) {
				continue
			}
			limit := directMaxFPSHD
			if st.Width > 0 && st.Width <= directSDWidth && st.Height > 0 && st.Height <= 720 {
				blocks := ((st.Width + 15) / 16) * ((st.Height + 15) / 16)
				if float64(blocks)*math.Min(rate, directMaxFPSSD) <= directMaxBlockRate {
					limit = directMaxFPSSD
				}
			}
			return math.Min(rate, limit)
		}
	}
	return 30
}

// Match the chosen track, including the server's default when none was named.
func needsStereoConversion(src jellyfin.MediaSource, audio string) bool {
	// PlaybackInfo can replace the selected stream's channel count with the
	// planned output count. Its conversion reason still describes the source.
	if u, err := url.Parse(src.TranscodingURL); err == nil {
		for key, values := range u.Query() {
			if strings.EqualFold(key, "TranscodeReasons") {
				for _, value := range values {
					for _, reason := range strings.Split(value, ",") {
						if reason == "AudioChannelsNotSupported" || reason == "AudioCodecNotSupported" {
							return true
						}
					}
				}
			}
		}
	}
	index, err := strconv.Atoi(audio)
	if err != nil && src.DefaultAudioStream != nil {
		index, err = *src.DefaultAudioStream, nil
	}
	for _, st := range src.MediaStreams {
		if !strings.EqualFold(st.Type, "Audio") || (err == nil && st.Index != index) {
			continue
		}
		if st.Channels < 1 || st.Channels > 2 {
			return true
		}
		switch strings.ToLower(st.Codec) {
		case "aac", "ac3", "eac3", "dts", "dca", "mp3", "flac", "opus", "vorbis", "pcm":
			return false
		default:
			return true
		}
	}
	return false
}

func interlacedVideo(src jellyfin.MediaSource) bool {
	for _, st := range src.MediaStreams {
		if strings.EqualFold(st.Type, "Video") {
			return st.IsInterlaced
		}
	}
	return false
}

// logf writes an app line into the playback log, beside jfplay's output.
func (s *Session) logf(format string, args ...any) {
	if s.lf != nil {
		_, _ = fmt.Fprintf(s.lf, "app: "+format+"\n", args...)
	}
}

// fallbackLocked replaces a direct stream whose worker asked for a transcode
// (the pre-check failed, the core refused it, dropped its pictures as too
// large, or could not keep up) with a server transcode at the same position.
// It runs at most once a session, so a transcode that fails in turn ends
// playback with its error. It reports whether it took over the worker's exit;
// opMu is held.
func (s *Session) fallbackLocked(err error) bool {
	code := workerExitCode(err)
	if !workerNeedsTranscode(code) {
		return false
	}
	s.mu.Lock()
	if (!s.direct && !s.videoCopy) || s.fellBack || s.closing || s.stopRequested {
		s.mu.Unlock()
		return false
	}
	s.fellBack = true
	s.mu.Unlock()
	s.restartTranscodeLocked(0, "direct stream needs a transcode (jfplay exit %d); restarting at %.3f s", code)
	return true
}

// noPictureFallbackLocked replaces a stream the core decoded but never
// showed (jfplay exit 9), or a transcode whose pictures it dropped as too
// large (exit 10), with a transcode of at most 854x480 at the same
// position: a patron's server made 1280x720 transcodes with an Intel
// hardware encoder that the core never showed, while its 854x480 ones
// played. Every later start of the session stays at that size, so it runs
// at most once a session and a small transcode that fails in turn ends
// playback with its error. It reports whether it took over the worker's
// exit; opMu is held.
func (s *Session) noPictureFallbackLocked(err error) bool {
	code := workerExitCode(err)
	why := "no picture shown"
	switch code {
	case workerExitNoPicture:
	case workerExitTooLarge:
		why = "pictures too large for the core"
	default:
		return false
	}
	s.mu.Lock()
	if s.smallTranscode || s.closing || s.stopRequested {
		s.mu.Unlock()
		return false
	}
	s.smallTranscode = true
	s.mu.Unlock()
	s.restartTranscodeLocked(noPictureRestartDelay, "%s (jfplay exit %d); restarting at %.3f s as a transcode of at most 854x480", why, code)
	return true
}

// smallOpenRetryLocked opens a small transcode once more when its worker
// could not open the stream (jfplay exit 4) soon after it started: the
// server that showed no picture took the new decision but closed the first
// connection without a byte, still tearing down its old transcoder. It runs
// at most once a session, after the same wait, so a second failure ends
// playback with its error. It reports whether it took over the worker's
// exit; opMu is held.
func (s *Session) smallOpenRetryLocked(err error) bool {
	code := workerExitCode(err)
	if code != workerExitOpenFailed {
		return false
	}
	s.mu.Lock()
	ran := time.Since(s.startedAt)
	if !s.smallTranscode || s.smallRetried || s.closing || s.stopRequested || ran > noPictureOpenRetryWindow {
		s.mu.Unlock()
		return false
	}
	s.smallRetried = true
	s.mu.Unlock()
	s.restartTranscodeLocked(noPictureRestartDelay, "small transcode did not open (jfplay exit %d) %.1f s after its start; starting it once more at %.3f s", code, ran.Seconds())
	return true
}

// serverRefused reports whether a start failed with the server's answer (a
// refusal, or no stream on offer) and not on the way to it: a server that
// cannot be reached fails the same with or without a subtitle.
func serverRefused(err error) bool {
	var ne net.Error
	return err != nil && !errors.As(err, &ne)
}

// loseSubtitle gives up a text track the server was to burn in, when this
// session has shown no picture with it: the track is remembered as lost
// (Player.LoseSubtitle), so the next request leaves it out and the app
// says so, and the session notes that the stream without it is on trial
// (failSubtitleTrial). It reports whether it did; a picture track, or a
// burn-in that has worked, is not the app's to give up. opMu is held.
func (s *Session) loseSubtitle(id string) bool {
	if id == "" || id == "-1" || s.p.LoseSubtitle == nil {
		return false
	}
	s.mu.Lock()
	shown := s.burnShown == id
	s.mu.Unlock()
	if shown {
		return false
	}
	for _, st := range s.item.Subs {
		if st.ID == id && st.Text {
			s.p.LoseSubtitle(s.item.ID, id, true)
			s.mu.Lock()
			s.subTrial = id
			s.mu.Unlock()
			return true
		}
	}
	return false
}

// failSubtitleTrial closes a trial loseSubtitle opened that is still open
// (a picture closes it: updateLocked). A stream that failed without the
// subtitle too says nothing about the subtitle, so the track is no longer
// held as lost and its next start tries the burn-in again.
func (s *Session) failSubtitleTrial() {
	s.mu.Lock()
	id := s.subTrial
	s.subTrial = ""
	s.mu.Unlock()
	if id != "" && s.p.LoseSubtitle != nil {
		s.p.LoseSubtitle(s.item.ID, id, false)
	}
}

// subtitleFallbackLocked starts a stream again without the text subtitle
// the server was to burn in, when its worker could not open it (jfplay
// exit 4) or was sent nothing (exit 8) before any picture: a server that
// refuses a subtitle's file may fail to burn it in as well, and the film
// then plays without it, as it did before the app asked for the burn-in.
// It runs once a track (loseSubtitle), after the other retries have
// passed. It reports whether it took over the worker's exit; opMu is held.
func (s *Session) subtitleFallbackLocked(err error) bool {
	code := workerExitCode(err)
	if code != workerExitOpenFailed && code != workerExitOpenTimeout {
		return false
	}
	s.mu.Lock()
	off := s.started || s.closing || s.stopRequested
	s.mu.Unlock()
	burn := s.burned
	if off || !s.loseSubtitle(burn) {
		return false
	}
	s.restartLocked(0, "the stream with subtitle "+burn+" burned in did not open (jfplay exit %d); restarting at %.3f s without it", code)
	return true
}

// restartTranscodeLocked starts the session's item again as a transcode at
// the finished worker's position (restartLocked). opMu is held.
func (s *Session) restartTranscodeLocked(wait time.Duration, why string, args ...any) {
	s.mu.Lock()
	s.forceTranscode = true
	s.mu.Unlock()
	s.restartLocked(wait, why, args...)
}

// restartLocked starts the session's item again at the finished worker's
// position, logging why: a format taking args and then the position. A
// wait above zero gives the server that long before the new decision,
// unless playback is stopped meanwhile. opMu is held.
func (s *Session) restartLocked(wait time.Duration, why string, args ...any) {
	s.updateLocked(false) // the worker's final position
	s.mu.Lock()
	ps, started := s.state, s.started
	s.started = false
	s.cmd, s.cmdDone = nil, nil
	s.mu.Unlock()
	s.logf(why, append(args, ps.Position)...)
	if started && ps.PlaySessionID != "" {
		// end the stream's play session; the transcode reports its own start
		client := s.client()
		if s.async {
			s.p.reportAsync(func() { _ = client.ReportStopped(context.Background(), ps) }, false)
		} else {
			_ = client.ReportStopped(context.Background(), ps)
		}
	}
	_ = os.Remove(s.p.Status)
	if wait > 0 {
		s.mu.Lock()
		stopping := s.closing || s.stopRequested
		s.mu.Unlock()
		if stopping {
			return
		}
		noPictureSleep(wait)
		// a stop asked for during the wait ends the session without a restart:
		// Stop finishes it once it has opMu
		s.mu.Lock()
		stopping = s.closing || s.stopRequested
		s.mu.Unlock()
		if stopping {
			return
		}
	}
	// startContext takes whole seconds: round to nearest rather than truncate
	if err := s.startContext(int(math.Round(ps.Position)), false, s.sessionContext()); err != nil {
		s.finishLocked(s.suppressStopCancellation(err))
	}
}

// fileAudioIndex is the index jfplay opens for Jellyfin audio stream index
// of a source played as stored. Jellyfin numbers a source's streams itself:
// subtitle (and audio) files found beside the video go in front of the
// file's own streams and the whole list is renumbered from zero, so with
// one subtitle file beside it the file's audio stream 1 is Jellyfin's
// stream 2, and asking jfplay for stream 2 plays no audio at all. The
// file's index is the Jellyfin index less the external streams numbered
// before it. A stream the source does not list passes through unchanged;
// a track that is itself a separate file cannot come from the direct stream.
func fileAudioIndex(streams []jellyfin.MediaStream, index int) (int, error) {
	external := 0
	for _, st := range streams {
		if st.IsExternal && st.Index < index {
			external++
		}
	}
	for _, st := range streams {
		if st.Index != index {
			continue
		}
		if st.IsExternal {
			return 0, fmt.Errorf("audio track %d is a separate file, which the direct stream cannot carry", index)
		}
		if !strings.EqualFold(st.Type, "Audio") {
			return 0, fmt.Errorf("Jellyfin stream %d is not an audio track", index)
		}
		return index - external, nil
	}
	return index, nil
}

// workerExitCode is a worker's exit status, -1 when it did not exit with one.
func workerExitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// workerExitError words a worker exit that ends the session. jfplay exit 8
// is a stream that sent nothing while it was being opened: the server took
// the request and answered with no video. Exit 9 is a stream the core
// decoded but never showed, and exit 10 one whose pictures it dropped as too
// large, after the small transcode retry was used. The playback log says so
// for the report; the error carries the worker's exit. Other errors pass
// through unchanged.
func (s *Session) workerExitError(err error) error {
	switch code := workerExitCode(err); code {
	case workerExitOpenTimeout:
		s.logf("stream open timed out (jfplay exit %d): the server accepted the request but sent no video", code)
		return noVideoError{err}
	case workerExitNoPicture:
		s.logf("no picture shown (jfplay exit %d): the core decoded the video but showed none", code)
		return noPictureError{err}
	case workerExitTooLarge:
		s.logf("pictures too large (jfplay exit %d): the core dropped them as larger than it decodes", code)
		return tooLargeError{err}
	}
	return err
}

// gatewayFailed takes a request the gateway answered with 502 (the server
// said no, or the connection or its playlist failed). Each goes into the
// playback log, where a report shows which side failed. A transcode whose
// first media request the server refuses is not coming: Jellyfin answers so
// when its transcoder did not start, and jfplay would otherwise wait out its
// socket timeout on a black screen. That ends playback at once, with the
// server's status. A stream played as stored, a remux, a small transcode
// that still has its one re-open (smallOpenRetryLocked) and a stream that
// was already playing keep the worker's own handling. It runs on the
// gateway's goroutine; w is the gateway's own.
//
// Only a stream's first gatewayLogLimit failures are logged: a server that
// refuses every segment of a playing stream is asked for each one left in
// the playlist, hundreds in a second, and the lines would push the rest of
// the playback out of the report.
func (s *Session) gatewayFailed(g *jellyfin.Gateway, f jellyfin.GatewayFailure, w *gatewayWatch) {
	switch n := w.failures.Add(1); {
	case n <= gatewayLogLimit:
		s.logf("gateway: %s", f)
	case n == gatewayLogLimit+1:
		s.logf("gateway: more requests of this stream failed; not logged")
	}
	if !f.Refused() || !f.BeforeMedia || f.Playlist {
		return
	}
	s.mu.Lock()
	leave := s.direct || s.videoCopy || (s.smallTranscode && !s.smallRetried) || s.closing || s.stopRequested
	s.mu.Unlock()
	if leave {
		return
	}
	w.end.Do(func() { go s.endRefused(g, f.Status) })
}

// gatewayWatch is what a session keeps for one gateway's failures.
type gatewayWatch struct {
	failures atomic.Int32
	end      sync.Once
}

const gatewayLogLimit = 3

// endRefused ends the session whose gateway g had its first media request
// refused, unless the session has moved on from that stream meanwhile.
func (s *Session) endRefused(g *jellyfin.Gateway, status int) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	gone := s.closing || s.stopRequested || s.gateway != g
	s.mu.Unlock()
	if gone {
		return
	}
	s.logf("transcode refused (HTTP %d): the server accepted the request but refused its first video; ending playback", status)
	s.stopProcessLocked()
	s.finishLocked(transcodeRefusedError{status})
}

// transcodeRefusedError is the failure line for a transcode the server
// refused to deliver.
type transcodeRefusedError struct{ status int }

func (e transcodeRefusedError) Error() string {
	return "The server could not transcode this title (HTTP " + strconv.Itoa(e.status) + ")"
}

// streamLostLocked turns a worker's clean end into a failure when the server
// stopped sending the stream part-way. A server that refuses a playing
// stream's segments (its transcoder died, or the server went away) makes
// the HLS demuxer skip every segment left in the playlist and report the end
// of the input, so jfplay plays out what it has and exits 0 as it does at a
// real ending, and the app would return to its menu without a word. The
// signs are the gateway's last media requests all failing and a position
// more than streamLostMargin short of the end; the margin is the one the
// playback screen uses to call an item finished. Any other exit, an unknown
// duration and a failure the stream recovered from pass through. opMu is held.
func (s *Session) streamLostLocked(err error, g *jellyfin.Gateway) error {
	if err != nil || g == nil {
		return err
	}
	n, last := g.Trailing()
	if n == 0 {
		return nil
	}
	st := readPlayerStatus(s.p.Status)
	position, e1 := strconv.ParseFloat(st["position"], 64)
	duration, e2 := strconv.ParseFloat(st["duration"], 64)
	if e1 != nil || e2 != nil || duration <= 0 || position >= duration-streamLostMargin {
		return nil
	}
	s.logf("stream lost: the last %d media requests failed (%s) and playback ended at %.0f of %.0f s", n, last.Reason, position, duration)
	return streamLostError{last.Status}
}

// streamLostMargin is how far from its end, in seconds, a stream may stop
// and still be taken as finished.
const streamLostMargin = 30

// streamLostError is the failure line for a stream the server stopped
// sending; status is the server's last answer, 0 when the connection failed.
type streamLostError struct{ status int }

func (e streamLostError) Error() string {
	if e.status == 0 {
		return "The server stopped sending video (connection lost)"
	}
	return "The server stopped sending video (HTTP " + strconv.Itoa(e.status) + ")"
}

// noVideoError is the failure line for a stream that never came.
type noVideoError struct{ err error }

func (e noVideoError) Error() string {
	return "The server accepted the request but sent no video"
}
func (e noVideoError) Unwrap() error { return e.err }

// noPictureError is the failure line for a stream the core never showed.
type noPictureError struct{ err error }

func (e noPictureError) Error() string {
	return "The video was received but the decoder showed no picture"
}
func (e noPictureError) Unwrap() error { return e.err }

// tooLargeError is the failure line for a stream whose pictures the core dropped.
type tooLargeError struct{ err error }

func (e tooLargeError) Error() string {
	return "The video is larger than the decoder can show"
}
func (e tooLargeError) Unwrap() error { return e.err }
