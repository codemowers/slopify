// Command slopify-room listens to the speakers of a HiFiBerry Beocreate with a USB
// microphone and works out the delay and level of each pair of outputs. It needs
// "slopify-dsp serve", whose mixer controls it uses.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

const usage = `Usage:
  slopify-room info                     microphones, and the last measurement
  slopify-room measure -mic card        play sweeps from the speakers and listen
  slopify-room apply                    set the delays and levels it found
`

// status is what the web page shows. It is lost at a reboot.
type status struct {
	State   string  `json:"state"` // running, done, failed or empty
	Step    string  `json:"step,omitempty"`
	Percent int     `json:"percent"`
	Error   string  `json:"error,omitempty"`
	Applied bool    `json:"applied"`
	Result  *result `json:"result,omitempty"`
}

type store string

func (s store) read() (st status) {
	if data, err := os.ReadFile(string(s)); err == nil && json.Unmarshal(data, &st) != nil {
		st = status{}
	}
	return st
}

func (s store) write(st status) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(string(s)), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(string(s)+".tmp", data, 0o644); err != nil {
		return err
	}
	return os.Rename(string(s)+".tmp", string(s))
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("wrong arguments\n" + usage)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	card := fs.String("card", "sndrpihifiberry", "ALSA card with the DSP's controls")
	state := fs.String("state", "/var/run/slopify-room/state.json", "file with the progress and the last result")
	mic := fs.String("mic", "", "ALSA card of the microphone")
	player := fs.String("player", "/etc/init.d/slopify-player", "init script of the player, which has to let go of the sound card; empty for none")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	file := store(*state)
	switch args[0] {
	case "info":
		return json.NewEncoder(os.Stdout).Encode(describe(*card, file.read()))
	case "measure":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return measure(ctx, *card, *mic, *player, file)
	case "apply":
		return apply(*card, file)
	}
	return errors.New("wrong arguments\n" + usage)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "slopify-room:", err)
		os.Exit(1)
	}
}
