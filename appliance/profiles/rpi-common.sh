# Shared Raspberry Pi Image Builder packages and boot configuration.
. "$SLOPIFY_OPENWRT/profiles/common.sh"
SLOPIFY_GOARCH=arm64
SLOPIFY_SOUND_SOC="ac97 adau1977-adc allo-boss2-dac allo-boss-dac allo-digione allo-katana-codec allo-piano-dac allo-piano-dac-plus audioinjector-isolated-soundcard audioinjector-octo-soundcard audioinjector-pi-soundcard audiosense-pi bcm2835-i2s chipdip-dac dacberry-soundcard digidac1-soundcard dionaudio-loco dionaudio-loco-v2 dmic fe-pi googlevoicehat hifiberry-adc hifiberry-amp hifiberry-dac hifiberry-dacplus hifiberry-dacplusadc hifiberry-dacplusadc-pro hifiberry-dacplusdsp hifiberry-dacplushd hifiberry-digi iqaudio-codec iqaudio-dac iqaudio-digi i-sabe-q2m justboom-both justboom-dac justboom-digi merus-amp pifi-40-amp pisound rpi-cirrus rpi-dac rpi-proto rpi-simple-soundcard rpi-wm8804-soundcard spdif wm8960"
SLOPIFY_PROFILE_PACKAGES="$(for soc in $SLOPIFY_SOUND_SOC; do printf 'kmod-sound-soc-%s ' "$soc"; done)kmod-input-evdev kmod-input-gpio-encoder kmod-input-gpio-keys kmod-hwmon-raspberrypi kmod-spi-bcm2835 kmod-i2c-bcm2835 prometheus-node-exporter-lua-hwmon kmod-brcmfmac cypress-firmware-43430-sdio brcmfmac-nvram-43430-sdio cypress-firmware-43455-sdio brcmfmac-nvram-43455-sdio"
# Go commands and files from the repository, for slopify_prepare in /player:
# the DSP compiler, the loader and service for a HiFiBerry Beocreate, and the
# measuring tool for its speakers.
SLOPIFY_EXTRA_TOOLS="dsp/cmd/slopify-dspc dsp/cmd/slopify-dsp dsp/cmd/slopify-room"
SLOPIFY_EXTRA_FILES="dsp/examples/stereo.yml dsp/examples/stereo-bass.yml dsp/examples/two-way.yml"
slopify_prepare() {
	cp -rp "$SLOPIFY_OPENWRT/files-rpi/." slopify-files/
	mkdir -p slopify-files/etc/slopify-dsp/examples
	cp /player/stereo.yml slopify-files/etc/slopify-dsp/speaker.yml
	cp /player/stereo.yml /player/stereo-bass.yml /player/two-way.yml slopify-files/etc/slopify-dsp/examples/
	chmod -R u=rwX,go=rX slopify-files
	if ! grep -q '^# Slopify speaker:' target/linux/bcm27xx/image/config.txt; then
		cat "$SLOPIFY_OPENWRT/profiles/rpi-3-config.txt" >> target/linux/bcm27xx/image/config.txt
	fi
	# kmodloader ignores the firmware's snd_bcm2835.enable_hdmi on the command line.
	mkdir -p slopify-files/etc/modules.d
	echo 'snd-bcm2835 enable_hdmi=1' > slopify-files/etc/modules.d/68-sound-arm-bcm2835
}
