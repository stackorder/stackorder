package api

import (
	"errors"
	"fmt"
	"net/http"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/store"
)

func (s *server) listFreezes(w http.ResponseWriter, r *http.Request, id identity) error {
	var repo *store.Repo
	if name := r.URL.Query().Get("repo"); name != "" {
		rp, err := s.freezeRepo(r, id, name)
		if err != nil {
			return err
		}
		repo = &rp
	}
	active, err := s.db.ListActiveFreezes(r.Context(), s.now())
	if err != nil {
		return fmt.Errorf("list freezes: %w", err)
	}
	out := v1.FreezeList{Freezes: []v1.Freeze{}, CanFreezeServer: id.isAdmin()}
	for _, f := range active {
		switch {
		case f.ServerWide():
		case !id.sees(f.Account), repo != nil && *f.RepoID != repo.ID:
			continue
		}
		out.Freezes = append(out.Freezes, f.ToV1())
	}
	if repo != nil {
		can, err := s.canFreeze(r, id, *repo)
		if err != nil {
			s.log.WarnContext(r.Context(), "check whether the caller may freeze a repository", "repo", repo.FullName, "error", err)
		}
		out.CanFreeze = &can
	}
	s.writeJSON(w, r, http.StatusOK, out)
	return nil
}

func (s *server) createFreeze(w http.ResponseWriter, r *http.Request, id identity) error {
	var req v1.CreateFreezeRequest
	if err := decodeJSON(r, &req, true); err != nil {
		return err
	}
	var repo *store.Repo
	if req.Repo == "" {
		if !id.isAdmin() {
			return forbidden("a server-wide freeze requires an administrator API key")
		}
	} else {
		rp, err := s.freezeRepo(r, id, req.Repo)
		if err != nil {
			return err
		}
		if err := s.requireFreeze(r, id, rp); err != nil {
			return err
		}
		repo = &rp
	}
	out, err := s.runs.SetFreeze(r.Context(), id.Actor(), repo, req)
	if err != nil {
		return err
	}
	s.writeJSON(w, r, http.StatusCreated, out)
	return nil
}

func (s *server) liftFreeze(w http.ResponseWriter, r *http.Request, id identity) error {
	freezeID, err := parseID(r.PathValue("id"), "freeze")
	if err != nil {
		return err
	}
	missing := notFound(fmt.Sprintf("no active freeze %s", freezeID))
	f, err := s.db.GetFreeze(r.Context(), freezeID)
	if errors.Is(err, store.ErrNotFound) {
		return missing
	}
	if err != nil {
		return fmt.Errorf("get freeze: %w", err)
	}
	switch {
	case f.LiftedAt != nil:
		return missing
	case f.ServerWide():
		if !id.isAdmin() {
			return forbidden("lifting a server-wide freeze requires an administrator API key")
		}
	default:
		if !id.sees(f.Account) {
			return missing
		}
		repo, err := s.db.GetRepo(r.Context(), *f.RepoID)
		if err != nil {
			return fmt.Errorf("get repository: %w", err)
		}
		if err := s.requireFreeze(r, id, repo); err != nil {
			return err
		}
	}
	out, err := s.runs.LiftFreeze(r.Context(), id.Actor(), freezeID)
	if err != nil {
		return err
	}
	s.writeJSON(w, r, http.StatusOK, out)
	return nil
}

func (s *server) freezeRepo(r *http.Request, id identity, name string) (store.Repo, error) {
	repo, err := s.db.GetRepoByName(r.Context(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Repo{}, fmt.Errorf("get repository: %w", err)
	}
	if err != nil || !id.sees(repo.Account) {
		return store.Repo{}, notFound("repository " + name + " not found")
	}
	return repo, nil
}

// canFreeze reports whether the caller may set and lift a freeze of repo,
// which it sees: an API key that is not read-only, or a session whose user
// has admin permission on the repository.
func (s *server) canFreeze(r *http.Request, id identity, repo store.Repo) (bool, error) {
	switch id.Kind {
	case principal.APIKey:
		return !id.ReadOnly, nil
	case principal.Session:
		ok, err := s.runs.CanAdministerRepo(r.Context(), id.Login, repo.ID)
		if err != nil {
			return false, fmt.Errorf("check admin permission of %s on %s: %w", id.Login, repo.FullName, err)
		}
		return ok, nil
	}
	return false, nil
}

func (s *server) requireFreeze(r *http.Request, id identity, repo store.Repo) error {
	ok, err := s.canFreeze(r, id, repo)
	if err != nil {
		return err
	}
	if !ok {
		return forbidden(id.Login + " needs admin permission on " + repo.FullName + " to freeze it")
	}
	return nil
}
