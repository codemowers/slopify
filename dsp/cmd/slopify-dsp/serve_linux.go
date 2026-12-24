package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/codemowers/slopify/internal/alsa"
)

func serve(d *dsp, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	card := fs.String("card", "sndrpihifiberry", "ALSA card that gets the controls")
	name := fs.String("name", "DSP", "name of the volume control")
	chip := fs.String("gpiochip", "/dev/gpiochip0", "GPIO device of the mute pin")
	pin := fs.Int("mute-gpio", 27, "GPIO that mutes the amplifiers while high; 27 on a Beocreate")
	volume := fs.Float64("volume", -40, "volume in dB at every start")
	state := fs.String("state", "", "file that remembers the knobs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || !(*volume >= volumeBottom && *volume <= 0) || *pin < 0 {
		return errors.New("serve needs one image, and a volume from -60 to 0 dB")
	}
	mute, err := openMute(*chip, *pin) // first, so that everything else happens in silence
	if err != nil {
		return err
	}
	p, err := readProgram(fs.Arg(0))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	log.SetFlags(0)
	s := &server{dsp: d, program: p, mute: mute, statePath: *state, log: log.Printf, now: time.Now}
	list := []alsa.UserControl{
		{Name: *name + " Playback Volume", Max: volumeSteps, MinDB: int(volumeBottom * 100), StepDB: int(volumeStep * 100),
			MuteAtMin: true, Initial: int((*volume - volumeBottom) / volumeStep)},
		{Name: *name + " Playback Switch", Switch: true, Initial: 1},
	}
	for i, v := range s.savedKnobs() {
		k := p.knobs[i]
		c := alsa.UserControl{Name: k.controlName(), Max: k.max() - k.Min, Choices: k.Choices, Initial: v}
		if k.Unit == "dB" {
			c.MinDB, c.StepDB = 100*k.Min, 100
		}
		list = append(list, c)
	}
	if choices := p.measureChoices(); len(choices) > 1 {
		list = append(list, alsa.UserControl{Name: "Measure", Choices: choices, Max: len(choices) - 1})
	}
	k, err := alsa.AddUserControls(*card, list)
	if err != nil {
		return err
	}
	err = s.run(ctx, k)
	if closeErr := k.Close(); closeErr != nil && err == nil {
		err = fmt.Errorf("removing the ALSA controls: %w", closeErr)
	}
	return err
}
