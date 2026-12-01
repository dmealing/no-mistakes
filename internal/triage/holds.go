package triage

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
)

// BundleHoldsName is the hold list: small fixes parked to ride with a later
// run of the same project instead of taking a validation run of their own.
// It lives under the no-mistakes home beside the override log, one JSON
// object per line, and is machine-wide, so every checkout and every agent on
// the machine sees the same list.
const BundleHoldsName = "bundle-holds.ndjson"

// BundleHold is one held fix: what it is, where it is, and how big.
type BundleHold struct {
	// Repository is the project key (ProjectKey of the upstream URL), so
	// clones of one upstream share their holds.
	Repository string `json:"repository"`
	// RepoID is the registration the hold was made from, when there is one;
	// it locates a checkout for the merged-head check.
	RepoID          string      `json:"repo_id,omitempty"`
	Branch          string      `json:"branch"`
	Head            string      `json:"head"`
	ProductionLines int         `json:"production_lines"`
	Dirs            []string    `json:"dirs"`
	Review          ReviewClass `json:"review"`
	At              string      `json:"at"`
	Note            string      `json:"note,omitempty"`
}

// HeldAt is when the fix was held; the zero time when At does not parse.
func (h BundleHold) HeldAt() time.Time {
	t, _ := time.Parse(time.RFC3339, h.At)
	return t
}

// Age is how long the fix has been held at now.
func (h BundleHold) Age(now time.Time) time.Duration {
	at := h.HeldAt()
	if at.IsZero() || now.Before(at) {
		return 0
	}
	return now.Sub(at)
}

// Overdue reports whether the hold is older than max; a non-positive max
// never makes a hold overdue.
func (h BundleHold) Overdue(now time.Time, max time.Duration) bool {
	return max > 0 && h.Age(now) > max
}

// BundleHoldsPath returns the hold list under the no-mistakes home root.
func BundleHoldsPath(root string) string { return filepath.Join(root, BundleHoldsName) }

// ReadBundleHolds returns every entry of the hold list under root, oldest
// first by held time (a re-held branch keeps its original time, so file order
// is not age order). A missing file is an empty list; a line that does not parse is
// skipped, so one bad write cannot hide the rest.
func ReadBundleHolds(root string) ([]BundleHold, error) {
	data, err := os.ReadFile(BundleHoldsPath(root))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return parseBundleHolds(data), nil
}

func parseBundleHolds(data []byte) []BundleHold {
	var holds []BundleHold
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var h BundleHold
		if json.Unmarshal(line, &h) != nil || h.Repository == "" || h.Branch == "" {
			continue
		}
		holds = append(holds, h)
	}
	sort.SliceStable(holds, func(i, j int) bool { return holds[i].HeldAt().Before(holds[j].HeldAt()) })
	return holds
}

// PutBundleHold adds h to the hold list, replacing an earlier hold of the
// same branch of the same project (holding again refreshes the head and size
// but keeps the original time, so re-holding cannot reset an overdue clock).
func PutBundleHold(root string, h BundleHold) (BundleHold, error) {
	if h.At == "" {
		h.At = time.Now().UTC().Format(time.RFC3339)
	}
	h.Branch = ShortBranch(h.Branch)
	err := updateBundleHolds(root, func(holds []BundleHold) []BundleHold {
		out := holds[:0]
		for _, old := range holds {
			if old.Repository == h.Repository && old.Branch == h.Branch {
				h.At = old.At
				continue
			}
			out = append(out, old)
		}
		return append(out, h)
	})
	return h, err
}

// ReleaseBundleHold removes the hold of branch in repository and reports
// whether there was one.
func ReleaseBundleHold(root, repository, branch string) (bool, error) {
	branch = ShortBranch(branch)
	found := false
	err := updateBundleHolds(root, func(holds []BundleHold) []BundleHold {
		out := holds[:0]
		for _, h := range holds {
			if h.Repository == repository && h.Branch == branch {
				found = true
				continue
			}
			out = append(out, h)
		}
		return out
	})
	return found, err
}

// DropBundleHolds removes the given holds (matched by project, branch and
// held time, so a hold re-made since it was read is kept).
func DropBundleHolds(root string, drop []BundleHold) error {
	if len(drop) == 0 {
		return nil
	}
	gone := make(map[[3]string]bool, len(drop))
	for _, h := range drop {
		gone[[3]string{h.Repository, h.Branch, h.At}] = true
	}
	return updateBundleHolds(root, func(holds []BundleHold) []BundleHold {
		out := holds[:0]
		for _, h := range holds {
			if !gone[[3]string{h.Repository, h.Branch, h.At}] {
				out = append(out, h)
			}
		}
		return out
	})
}

// updateBundleHolds rewrites the hold list under an exclusive lock on a
// sibling lock file, through a temporary file renamed into place, so a
// concurrent writer never loses an entry and a reader never sees half a file.
func updateBundleHolds(root string, edit func([]BundleHold) []BundleHold) error {
	lock, err := os.OpenFile(BundleHoldsPath(root)+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := lockBundleHoldsFile(lock); err != nil {
		return fmt.Errorf("lock %s: %w", BundleHoldsName, err)
	}
	defer unlockBundleHoldsFile(lock)
	holds, err := ReadBundleHolds(root)
	if err != nil {
		return err
	}
	holds = edit(holds)
	var buf bytes.Buffer
	for _, h := range holds {
		line, err := json.Marshal(h)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(root, BundleHoldsName+".*.tmp")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), BundleHoldsPath(root)); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// HoldLimit is the combined production-line size a bundle of review class
// may reach: the cheap limit for cheap, the strong bundle size for strong.
func HoldLimit(class ReviewClass) int {
	if class == ReviewCheap {
		return SmallChangeLines
	}
	return StrongBundleLines
}

// HoldFits reports whether held fix h fits a change of lines production lines
// in directories dirs with review class class: a top-level directory in
// common, the same review class, and their combined size inside that class's
// limit.
func HoldFits(h BundleHold, dirs []string, class ReviewClass, lines int) bool {
	if h.Review != class || h.ProductionLines+lines > HoldLimit(class) {
		return false
	}
	return sharesDir(h.Dirs, dirs)
}

func sharesDir(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

// TopDirs returns the sorted top-level directories of paths; a file at the
// repository root is ".".
func TopDirs(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		dir := "."
		if i := strings.Index(p, "/"); i > 0 {
			dir = p[:i]
		}
		if !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	sort.Strings(out)
	return out
}

// LiveHoldsOptions locates what decides whether a hold still stands.
type LiveHoldsOptions struct {
	// Root is the no-mistakes home holding the list.
	Root string
	// DB is the run database; nil skips the entered-validation check.
	DB *db.DB
	// Dir, Key and BaseRef are the caller's checkout, its project key and
	// the ref its base branch is read from: holds of that project are checked
	// for a merged head there. Every hold, that project's included when the
	// checkout proves nothing, is also checked in its registered checkout
	// against origin/<default branch>.
	Dir, Key, BaseRef string
	// Persist rewrites the list without the holds that dropped out.
	Persist bool
}

// LiveBundleHolds returns the holds that still stand and the ones that have
// dropped out: a hold drops out when its branch entered validation (a run of
// that branch of the project was created after the hold) or its head is
// merged into the base. A fact that cannot be read keeps the hold.
func LiveBundleHolds(ctx context.Context, opts LiveHoldsOptions) (live, dropped []BundleHold, err error) {
	holds, err := ReadBundleHolds(opts.Root)
	if err != nil || len(holds) == 0 {
		return nil, nil, err
	}
	var repos []*db.Repo
	if opts.DB != nil {
		repos, _ = opts.DB.GetRepos()
	}
	runsByRepo := map[string][]*db.Run{}
	for _, h := range holds {
		if holdEnteredValidation(opts.DB, repos, runsByRepo, h) || holdMerged(ctx, opts, repos, h) {
			dropped = append(dropped, h)
			continue
		}
		live = append(live, h)
	}
	if opts.Persist && len(dropped) > 0 {
		_ = DropBundleHolds(opts.Root, dropped)
	}
	return live, dropped, nil
}

func holdEnteredValidation(d *db.DB, repos []*db.Repo, runsByRepo map[string][]*db.Run, h BundleHold) bool {
	if d == nil {
		return false
	}
	at := h.HeldAt()
	if at.IsZero() {
		return false
	}
	for _, r := range repos {
		if ProjectKey(r.UpstreamURL) != h.Repository && r.ID != h.RepoID {
			continue
		}
		runs, ok := runsByRepo[r.ID]
		if !ok {
			runs, _ = d.GetRunsByRepo(r.ID)
			runsByRepo[r.ID] = runs
		}
		for _, run := range runs {
			if ShortBranch(run.Branch) == h.Branch && run.CreatedAt >= at.Unix() {
				return true
			}
		}
	}
	return false
}

func holdMerged(ctx context.Context, opts LiveHoldsOptions, repos []*db.Repo, h BundleHold) bool {
	if h.Head == "" {
		return false
	}
	if opts.Dir != "" && opts.BaseRef != "" && h.Repository == opts.Key && isAncestor(ctx, opts.Dir, h.Head, opts.BaseRef) {
		return true
	}
	for _, r := range repos {
		if r.ID != h.RepoID && ProjectKey(r.UpstreamURL) != h.Repository {
			continue
		}
		if r.WorkingPath == "" || r.DefaultBranch == "" {
			continue
		}
		if isAncestor(ctx, r.WorkingPath, h.Head, "refs/remotes/origin/"+r.DefaultBranch) {
			return true
		}
	}
	return false
}

// isAncestor reports a proven ancestry only; a missing commit, ref or
// checkout is not proof.
func isAncestor(ctx context.Context, dir, commit, ref string) bool {
	if _, err := os.Stat(dir); err != nil {
		return false
	}
	_, code, err := gitOutput(ctx, dir, nil, "merge-base", "--is-ancestor", commit, ref)
	return err == nil && code == 0
}

// HeldSummary renders one hold for the `held:` line: branch, size, where,
// and age, marked when overdue.
func HeldSummary(h BundleHold, now time.Time, max time.Duration) string {
	s := fmt.Sprintf("%s (%s lines, %s, %s", h.Branch, GroupDigits(h.ProductionLines), strings.Join(h.Dirs, " "), FormatAge(h.Age(now)))
	if h.Overdue(now, max) {
		s += ", hold overdue"
	}
	return s + ")"
}

// FormatAge renders a hold age as 2h10m, 45m or 3d4h.
func FormatAge(d time.Duration) string {
	d = d.Truncate(time.Minute)
	days := int(d / (24 * time.Hour))
	hours := int(d % (24 * time.Hour) / time.Hour)
	mins := int(d % time.Hour / time.Minute)
	switch {
	case days > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh%02dm", hours, mins)
	default:
		return fmt.Sprintf("%dm", mins)
	}
}
