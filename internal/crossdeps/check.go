package crossdeps

import (
	"sort"

	"github.com/vaibhav1805/crossdep/internal/model"
	"github.com/vaibhav1805/crossdep/internal/store"
)

// Verify records, for each model claim, which rule-based readers back it. st
// must be built from the repos by the rule-based readers only (no crossdeps
// reader), so the model never checks itself. Manual entries are checked too,
// but keep their origin.
func Verify(f *File, st *store.Store) (backed, unbacked int) {
	for si := range f.Services {
		s := &f.Services[si]
		for di := range s.Dependencies {
			d := &s.Dependencies[di]
			c := &Check{BackedBy: []string{}, Flags: []string{}}
			d.Check = c
			fid, ferr := st.Resolve(s.Name)
			var det *store.EdgeDetail
			for _, to := range targets(*d) {
				tid, err := st.Resolve(to)
				if err != nil {
					continue
				}
				if c.Resolved == "" {
					c.Resolved = tid
				}
				if ferr != nil {
					continue
				}
				if e, err := st.EdgeEvidence(fid, tid); err == nil {
					det, c.Resolved = e, tid
					break
				}
			}
			if det == nil {
				c.Confidence = 0.5
				if d.Origin == OriginManual {
					c.Confidence = 0.8
				} else {
					c.Flags = append(c.Flags, "model-only")
				}
				if c.Resolved == "" {
					c.Flags = append(c.Flags, "unresolved-target")
				}
				unbacked++
				continue
			}
			seen := map[string]bool{}
			for _, ev := range det.Evidence {
				if ev.Reader == model.ReaderModelClaim || ev.Reader == model.ReaderManualEntry {
					continue
				}
				k := ev.Kind + "/" + ev.Reader
				if !seen[k] {
					seen[k] = true
					c.BackedBy = append(c.BackedBy, k)
				}
			}
			sort.Strings(c.BackedBy)
			c.Confidence = det.Edge.Confidence
			c.Flags = append(c.Flags, det.Edge.Flags...)
			backed++
		}
	}
	f.Generated.Checked = true
	return backed, unbacked
}

// targets lists names to try for a dependency's target: the name the model
// gave, then the contract, topic or store it named.
func targets(d Dependency) []string {
	out := []string{}
	for _, t := range []string{d.To, d.Via.Name} {
		if t != "" && (len(out) == 0 || out[len(out)-1] != t) {
			out = append(out, t)
		}
	}
	return out
}
