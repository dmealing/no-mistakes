package triage

import (
	"regexp"
	"slices"
	"strings"
)

// A bundle is one branch that carries more than one task. Which task a commit
// belongs to is what its author says it is, in the first of these it carries:
//
//   - a `Task: <id>` git trailer (several, or a comma-separated list, for a
//     commit that squashes several tasks);
//   - `[<id>]` at the start of the subject, right after a conventional-commit
//     prefix, or at the end;
//   - a task tag as the conventional-commit scope: `feat(task:<id>): ...`, or
//     an issue key, `feat(ABC-123): ...`;
//   - `Task: <id>` at the end of the subject.
//
// IDs compare without case. An ordinary scope (`feat(parser): ...`) names a
// module, not a task, and never counts.
//
// Commits with the same ID are one task however many there are, and once any
// commit names a task the unmarked ones are read as part of it. A branch with
// no marker is one change, except that three or more separate `fix` commits
// (isPoolFix) still read as a pool for the size limit.

// taskLogFormat is the `git log` format parseTaskLog reads: the subject, then
// the values of the Task trailers, one record per commit.
const taskLogFormat = "%s%x1f%(trailers:key=Task,valueonly,separator=%x2C)%x1e"

var (
	taskID           = `[A-Za-z0-9][A-Za-z0-9._/#-]*`
	taskIDValue      = regexp.MustCompile(`^` + taskID + `$`)
	autosquashPrefix = regexp.MustCompile(`(?i)^((fixup|squash|amend)!\s*)+`)
	taskLeadBracket  = regexp.MustCompile(`^(?:[A-Za-z]+(?:\([^)]*\))?!?:\s*)?\[(` + taskID + `)\](?:\s|:|$)`)
	taskTailBracket  = regexp.MustCompile(`\s\[(` + taskID + `)\]$`)
	taskScope        = regexp.MustCompile(`^[A-Za-z]+\((?:[Tt]ask[:/]\s*(` + taskID + `)|([A-Z][A-Z0-9]+-[0-9]+))\)!?:`)
	taskTailSubject  = regexp.MustCompile(`(?i)(?:^|\s)task:\s*(` + taskID + `)$`)
)

// notTaskBrackets are bracketed words with a meaning of their own.
var notTaskBrackets = []string{"skip-ci", "ci-skip", "no-ci"}

// bracketTaskID reports whether a bracketed word reads as a task ID rather
// than a label ([WIP], [docs]) or a character class ([a-z], [0-9]): at least
// four characters, with a digit or a hyphen.
func bracketTaskID(s string) bool {
	return len(s) >= 4 && strings.ContainsAny(s, "-0123456789") && !slices.Contains(notTaskBrackets, strings.ToLower(s))
}

// commitTasks returns the lower-cased task IDs one commit names.
func commitTasks(subject, trailers string) []string {
	var ids []string
	for _, v := range strings.Split(trailers, ",") {
		if v = strings.TrimSpace(v); taskIDValue.MatchString(v) {
			ids = append(ids, strings.ToLower(v))
		}
	}
	if len(ids) > 0 {
		return ids
	}
	subject = autosquashPrefix.ReplaceAllString(strings.TrimSpace(subject), "")
	for _, re := range []*regexp.Regexp{taskLeadBracket, taskTailBracket} {
		if m := re.FindStringSubmatch(subject); m != nil && bracketTaskID(m[1]) {
			return []string{strings.ToLower(m[1])}
		}
	}
	if m := taskScope.FindStringSubmatch(subject); m != nil {
		return []string{strings.ToLower(m[1] + m[2])}
	}
	if m := taskTailSubject.FindStringSubmatch(subject); m != nil {
		return []string{strings.ToLower(m[1])}
	}
	return nil
}

// parseTaskLog reads a taskLogFormat log: the distinct tasks named, sorted,
// and the number of separate fix commits.
func parseTaskLog(log string) (tasks []string, fixCommits int) {
	for _, rec := range strings.Split(log, "\x1e") {
		subject, trailers, _ := strings.Cut(strings.TrimLeft(rec, "\r\n"), "\x1f")
		if isPoolFix(subject) {
			fixCommits++
		}
		tasks = append(tasks, commitTasks(subject, trailers)...)
	}
	slices.Sort(tasks)
	return slices.Compact(tasks), fixCommits
}

// pool returns how many separate pieces of work the change carries and what
// to call them: the tasks its commits name, or, when none is named, its
// separate fix commits.
func (c Change) pool() (n int, noun string) {
	if len(c.Tasks) > 0 {
		return len(c.Tasks), "tasks"
	}
	return c.FixCommits, "separate fixes"
}

// taskSet is the tasks of the branches that would share one run. A branch
// that names none counts as one task of its own.
type taskSet map[string]bool

func (s taskSet) with(branch string, tasks []string) taskSet {
	out := make(taskSet, len(s)+len(tasks)+1)
	for k := range s {
		out[k] = true
	}
	for _, t := range tasks {
		out[t] = true
	}
	if len(tasks) == 0 {
		out["branch "+branch] = true
	}
	return out
}
