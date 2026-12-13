package job

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/stuparm/vidan/internal/knowledge"
)

var keyVar = regexp.MustCompile(`\{(group|source|labels\.([A-Za-z0-9_.-]{1,63}))\}`)

// jobKnowledge is a job's knowledge file.
type jobKnowledge struct {
	key, path string
	writable  bool
	k         knowledge.Knowledge
}

// knowledgeOf finds and reads the job's knowledge file: the pipeline's key
// template filled from the group and its first item's labels, in its
// directory (the pipeline's under the state directory by default). nil when
// the pipeline keeps none. A file that cannot be read is an error the job
// goes on without.
func (r *Runner) knowledgeOf(j Job) (*jobKnowledge, error) {
	kc := j.Pipeline.Knowledge
	if kc == nil {
		return nil, nil
	}
	var labels map[string]string
	if len(j.Items) > 0 {
		labels = j.Items[0].Labels
	}
	var missing string
	key := keyVar.ReplaceAllStringFunc(kc.Key, func(m string) string {
		sub := keyVar.FindStringSubmatch(m)
		switch {
		case sub[1] == "group":
			return j.Group
		case sub[1] == "source":
			return j.Pipeline.Source
		}
		v, ok := labels[sub[2]]
		if !ok && missing == "" {
			missing = sub[2]
		}
		return v
	})
	if missing != "" {
		return nil, fmt.Errorf("knowledge: the item has no label %s for the key %s", missing, kc.Key)
	}
	dir := kc.Dir
	if dir == "" {
		dir = filepath.Join(r.StateDir, "knowledge", j.Pipeline.Name)
	}
	path, err := knowledge.Path(dir, key)
	if err != nil {
		return nil, err
	}
	k, err := knowledge.Read(path)
	if err != nil {
		return nil, err
	}
	return &jobKnowledge{key: key, path: path, writable: kc.ReadOnly == nil || !*kc.ReadOnly, k: k}, nil
}

// learn writes what the job learned into its knowledge file, when runs may
// write it: the investigation's playbook, and a history line for an
// overview that was delivered (a line needs its link). It edits the file as
// it is now (knowledge.Update), not as the job read it when it started.
func (r *Runner) learn(jk *jobKnowledge, j Job, inv *Investigation, delivered Delivered, alertLink, rev, prState string) error {
	if jk == nil || !jk.writable || inv == nil {
		return nil
	}
	return knowledge.Update(jk.path, jk.key, func(k *knowledge.Knowledge) {
		if strings.TrimSpace(inv.Playbook) != "" {
			k.Playbook = inv.Playbook
		}
		if delivered.URL != "" {
			k.History = append(k.History, knowledge.HistoryLine(j.earliest(), delivered.URL, alertLink, prState, rev, inv.Signature, inv.RootCause))
		}
	})
}

// setPR sets pr: on the history line of the overview at summaryLink, once
// the fix that followed it says what came of it.
func (r *Runner) setPR(jk *jobKnowledge, summaryLink, prState string) error {
	if jk == nil || !jk.writable || summaryLink == "" {
		return nil
	}
	return knowledge.Update(jk.path, jk.key, func(k *knowledge.Knowledge) { knowledge.SetPR(k, summaryLink, prState) })
}
