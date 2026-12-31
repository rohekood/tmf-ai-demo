package erasure_test

import (
	"math/rand"
	"strings"
)

// differentialCorpus is the deterministic input set of TestCanonicalCustomerIDDifferentialTable: every
// accepted form of a few uuids, the exhaustive single-character mutations of the plain forms, a seeded
// sample of those of the wrapped forms, and every pair of wrapping characters around a uuid.
func differentialCorpus() []string {
	uuids := []string{
		"3f2c9d1e-7a4b-4c55-9e0a-1b2c3d4e5f60",
		"00000000-0000-0000-0000-000000000000",
		"ffffffff-ffff-ffff-ffff-ffffffffffff",
	}
	var in []string
	var bases []string
	for _, u := range uuids {
		up := strings.ToUpper(u)
		hex := strings.ReplaceAll(u, "-", "")
		bases = append(bases,
			u, up, u[:20]+up[20:], hex, strings.ToUpper(hex), "{"+u+"}", "{"+up+"}",
			"urn:uuid:"+u, "URN:UUID:"+u, "Urn:Uuid:"+up, "uRN:uUID:"+u,
			"urn:uuid:"+hex, "{"+hex+"}", "urn:uuid:{"+u+"}", "{urn:uuid:"+u+"}",
		)
	}
	in = append(in, bases...)
	in = append(in, "", " ", "\x00", "urn:uuid:", "erased-"+uuids[0], uuids[0]+"\n", " "+uuids[0])

	alphabet := []rune("0aFg-{}[(:x\x00\u00e9")
	mutate := func(base string, sample *rand.Rand) {
		r := []rune(base)
		positions := make([]int, 0, len(r))
		for i := range r {
			positions = append(positions, i)
		}
		if sample != nil { // a seeded sample of four positions
			sample.Shuffle(len(positions), func(i, j int) { positions[i], positions[j] = positions[j], positions[i] })
			positions = positions[:4]
		}
		for _, i := range positions {
			for _, a := range alphabet {
				sub := append([]rune(nil), r...)
				sub[i] = a
				in = append(in, string(sub))
				ins := append(append(append([]rune(nil), r[:i]...), a), r[i:]...)
				in = append(in, string(ins))
			}
			in = append(in, string(append(append([]rune(nil), r[:i]...), r[i+1:]...)))
		}
		for _, a := range alphabet {
			in = append(in, string(r)+string(a))
		}
	}
	// exhaustive on the hyphenated and the unhyphenated form, sampled on the rest
	mutate(uuids[0], nil)
	rnd := rand.New(rand.NewSource(11)) //nolint:gosec // a reproducible test corpus, not security
	for _, b := range bases[:15] {      // the forms of the first uuid
		mutate(b, rnd)
	}
	// every pair of wrapping characters around the plain and the braced uuid
	for _, a := range alphabet {
		for _, b := range alphabet {
			in = append(in, string(a)+uuids[0]+string(b), string(a)+hexOf(uuids[0])+string(b))
		}
	}
	return in
}

func hexOf(u string) string { return strings.ReplaceAll(u, "-", "") }
