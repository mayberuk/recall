package archive

import "strings"

// outside is the resolver's answer for a directory in no repo.
const outside = "outside any repo"

// placeFromArchive is the repo the archive already filed a session under, for a
// file that is read after its checkout was removed, when the resolver can no
// longer say. The first call reads every archived turn, so it is made only then.
func (in *intakeOf) placeFromArchive(session, cwd string) (string, error) {
	if in.archived == nil {
		in.archived = map[sessionDir]string{}
		note := func(e *entry) {
			notePlace(in.archived, e)
			if _, ok := in.archived[sessionDir{session: e.Session}]; !ok && e.Repo != "" && e.Repo != outside {
				in.archived[sessionDir{session: strings.Clone(e.Session)}] = strings.Clone(e.Repo)
			}
		}
		if _, _, err := in.s.scanBase(note); err != nil {
			return "", err
		}
		for _, t := range in.held.tails {
			stream := t.turns(t.torn)
			var e entry
			for _, ok := stream.next(&e); ok; _, ok = stream.next(&e) {
				note(&e)
			}
			if err := stream.fault(); err != nil {
				return "", err
			}
		}
	}
	if repo, ok := in.archived[sessionDir{session, cwd}]; ok {
		return repo, nil
	}
	return in.archived[sessionDir{session: session}], nil
}
