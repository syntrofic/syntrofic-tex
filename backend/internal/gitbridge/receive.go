package gitbridge

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/revlist"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/transactional"
)

const maxReceivedObjects = 20_000

type quarantineStore struct {
	*transactional.ObjectStorage
	temp    *filesystem.Storage
	objects int
	bytes   int64
}

func (s *quarantineStore) reserve(size int64) error {
	if size < 0 || size > maxFileBytes || size > maxTreeBytes-s.bytes || s.objects >= maxReceivedObjects {
		return fmt.Errorf("%w: Git object size or count limit exceeded", ErrInvalid)
	}
	s.objects++
	s.bytes += size
	return nil
}

func (s *quarantineStore) SetEncodedObject(object plumbing.EncodedObject) (plumbing.Hash, error) {
	if err := s.reserve(object.Size()); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.ObjectStorage.SetEncodedObject(object)
}

func (s *quarantineStore) RawObjectWriter(kind plumbing.ObjectType, size int64) (io.WriteCloser, error) {
	if err := s.reserve(size); err != nil {
		return nil, err
	}
	return s.temp.RawObjectWriter(kind, size)
}

func (s *Service) receive(ctx context.Context, req gitRequest, repo *repository, user, protocol string, body io.ReadCloser, out io.WriteCloser) error {
	options := &transport.ReceivePackRequest{GitProtocol: protocol, AdvertiseRefs: req.advertise, StatelessRPC: true}
	if req.advertise {
		return transport.ReceivePack(ctx, repo.storer, nil, out, options)
	}
	temp, cleanup, err := s.quarantine(req.projectID)
	if err != nil {
		logFailedRepository(req.projectID, err)
		return err
	}
	defer cleanup()
	store := repo.storer
	store.EncodedObjectStorer = &quarantineStore{ObjectStorage: transactional.NewObjectStorage(repo.objects, temp), temp: temp}
	options.Hooks.PreReceive = func(ctx context.Context, info *transport.PreReceiveInfo) error {
		return s.apply(ctx, req.projectID, user, repo, info)
	}
	return transport.ReceivePack(ctx, store, body, out, options)
}

func (s *Service) apply(ctx context.Context, project, user string, repo *repository, info *transport.PreReceiveInfo) error {
	if len(info.Commands) != 1 || info.Commands[0].Name != repo.branch {
		return fmt.Errorf("wrong branch; push only to %s", repo.state.Branch)
	}
	command := info.Commands[0]
	if command.New.IsZero() {
		return errors.New("cannot delete the project branch")
	}
	if command.Old.String() != repo.state.Head {
		return ErrConflict
	}
	old, err := object.GetCommit(repo.objects, command.Old)
	if err != nil {
		logFailedRepository(project, err)
		return errors.New("Git repository unavailable")
	}
	next, err := object.GetCommit(info.Storer, command.New)
	if err != nil {
		return errors.New("invalid git repo")
	}
	fast, err := old.IsAncestor(next)
	if err != nil {
		return errors.New("invalid git repo")
	}
	if !fast {
		return errors.New("forced push prohibited")
	}
	files, err := readFiles(info.Storer, next)
	if err != nil {
		if errors.Is(err, ErrInvalid) {
			return err
		}
		return errors.New("invalid git repo")
	}
	reachable, err := revlist.Objects(info.Storer, []plumbing.Hash{command.New}, []plumbing.Hash{command.Old})
	if err != nil {
		return errors.New("invalid git repo")
	}
	durable := &durableObjects{EncodedObjectStorer: repo.objects, root: repo.diskPath, hashes: map[plumbing.Hash]bool{}}
	if err := saveObjects(ctx, durable, info.Storer, reachable); err != nil {
		durable.removeCreated()
		logFailedRepository(project, err)
		return errors.New("Git repository unavailable")
	}
	push := Push{Before: repo.state, Head: command.New.String(), Files: files}
	if err := s.backend.Apply(ctx, project, user, push); err != nil {
		durable.removeCreated()
		switch {
		case errors.Is(err, ErrConflict):
			return ErrConflict
		case errors.Is(err, ErrForbidden), errors.Is(err, ErrNotFound):
			return ErrForbidden
		case errors.Is(err, ErrInvalid):
			return ErrInvalid
		default:
			logFailedRepository(project, err)
			return errors.New("could not update the project")
		}
	}
	return nil
}

func saveObjects(ctx context.Context, to *durableObjects, from storer.EncodedObjectStorer, objects []plumbing.Hash) error {
	for _, hash := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := to.HasEncodedObject(hash); err == nil {
			if err := to.syncPossiblyStaged(hash); err != nil {
				return err
			}
			continue
		} else if !errors.Is(err, plumbing.ErrObjectNotFound) {
			return err
		}
		encoded, err := from.EncodedObject(plumbing.AnyObject, hash)
		if err != nil {
			return err
		}
		actual, err := to.SetEncodedObject(encoded)
		if err != nil {
			return err
		}
		if actual != hash {
			return errors.New("Git object identity changed while saving")
		}
	}
	return to.sync()
}
