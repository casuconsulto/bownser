# ansi-label

blind labeling surface for the art-model shadow disagreements
(165 bursts, dec 13–27 2026, oz decision 2026-12-27).

`bursts.json` is blind by construction: id, ts, channel, nick, lines
only — no rule/model verdicts, shuffled with a fixed seed. the
verdict join file (`verdicts.json`, keyed by the same burst ids)
lives outside git and outside the served tree, in the service data
dir on ec2, for scoring after labels exist.

labels persist server-side in `data/labels.json` keyed by burst id;
the page resumes at the first unlabeled burst. keys: `a` art,
`c` chat, `s` skip, `u` back (relabel). login is the casu passcode.

live: https://api.casuconsulto.click/ansi-label/ (ec2 unit
`ansi-label`, port 8035, deployed via deployment driver manifest
`ansi-label`). labeling only — no model promotion, threshold, or
shadow change is wired to this.
