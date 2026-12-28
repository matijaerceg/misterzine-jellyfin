package ui

import (
	"context"
	"errors"
	"os"
	"time"

	"plexcrt/internal/jellyfin"
)

type localIntroAction uint8

const (
	localIntroNone localIntroAction = iota
	localIntroPlaying
	localIntroSkip
	localIntroCancel
)

func (a *App) requestLocalIntros(id string, play func([]*jellyfin.Item)) {
	client := a.Client
	a.requestServer(func(ctx context.Context) (func(), error) {
		lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		localIntros, err := client.LocalIntros(lookup, id)
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			return nil, err
		}
		if err != nil {
			a.Log.Printf("local intro lookup: %v", err)
		}
		return func() { play(localIntros) }, nil
	})
}

// playLocalIntros uses the same playback lifecycle as a title. Its clips
// never enter the watch queue, and their sessions each report their own ID.
// False means the viewer stopped before reaching the title.
func (a *App) playLocalIntros(localIntros []*jellyfin.Item, onFirstFrame func()) bool {
	for _, intro := range localIntros {
		a.Log.Printf("local intro clip %s (%s)", intro.Title, intro.ID)
		sess, err := a.startVideo(intro, 0, nil, nil)
		if err != nil {
			a.Log.Printf("local intro clip: %v", err)
			return true
		}
		ctl := newPlaying(a, intro, nil, 0, sess.SendUI, localIntroPlaying)
		ctl.onFirstFrame = onFirstFrame
		ctl.direct = sess.Direct
		ctl.starting, ctl.waitSpec = true, os.Getenv("PLEXCRT_WAIT_DOT")
		_, cleanExit := a.playLoop(sess, ctl)
		switch ctl.localIntro {
		case localIntroCancel:
			return false
		case localIntroSkip:
			return true
		}
		status := readPlayerStatus(a.Player.Status)
		if cleanExit && status["state"] == "ended" && status["error"] == "" {
			switch status["natural_end"] {
			case "1":
				continue
			case "0":
				return false // externally stopped before the input drained
			}
		}
		a.Log.Print("local intro clip did not finish, continuing to the title")
		return true
	}
	return true
}
