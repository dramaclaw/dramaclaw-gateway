package constant

const SeedAudio15Model = "doubao-seed-audio-1-5-261128"

func IsSeedAudio15Model(name string) bool {
	return name == SeedAudio15Model || name == "seed-audio-1.5"
}
