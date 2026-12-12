package localgit

import (
	"context"
	"fmt"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// NewPushGit builds objects in a managed checkout. Only immutable reads can
// come from the checkout; Head and IsAncestor remain authoritative API reads.
func NewPushGit(api repository.Git, local *Repository, dir, remote, branch, token string) repository.Git {
	return &pushGit{
		Reader: NewLocalFirst(api, local), Writer: local,
		dir: dir, remote: remote, branch: branch, token: token,
	}
}

type pushGit struct {
	repository.Reader
	repository.Writer
	dir, remote, branch, token string
}

func (g *pushGit) UpdateRef(ctx context.Context, expectedOld, next domain.RepositoryHead) error {
	return PushCommit(ctx, g.dir, g.remote, g.branch, expectedOld, next, g.token)
}

// PushCommit publishes a commit from a TOUKO-managed checkout, then refreshes
// that checkout. The remote may still reject a race after the head check.
func PushCommit(ctx context.Context, dir, remote, branch string, expectedOld, next domain.RepositoryHead, token string) error {
	if err := validateRemote(remote); err != nil {
		return fmt.Errorf("git push: %s", redact(err.Error(), token))
	}
	if err := validateBranch(branch); err != nil {
		return fmt.Errorf("git push: %s", redact(err.Error(), token))
	}
	if err := validateID(string(next)); err != nil {
		return fmt.Errorf("git push: invalid candidate commit")
	}
	if expectedOld != "" {
		if err := validateID(string(expectedOld)); err != nil {
			return fmt.Errorf("git push: invalid expected commit")
		}
	}
	ref := "refs/heads/" + branch
	if _, err := runGit(ctx, dir, nil, "check-ref-format", ref); err != nil {
		return fmt.Errorf("git push: invalid branch")
	}
	ctx, err := withNetworkProxy(ctx, remote)
	if err != nil {
		return err
	}
	if expectedOld != "" {
		head, err := RemoteHead(ctx, dir, remote, branch, token)
		if err != nil {
			return err
		}
		if head != expectedOld {
			return &domain.ConflictError{Base: expectedOld, Remote: head, Reason: "head_changed"}
		}
	}
	// Gallery images are already compressed; skip expensive delta searches.
	args := []string{"-c", "pack.compression=1", "-c", "pack.window=0",
		"push", "--progress", "--", remote, string(next) + ":" + ref}
	if token != "" {
		args = append([]string{"-c", "credential.helper=", "-c", "credential.helper=" + credentialHelper}, args...)
	}
	stderr, err := runNetwork(ctx, dir, token, false, networkIdleSeconds, networkAttempts, args...)
	if err != nil {
		return fmt.Errorf("git push: %w: %s", err, redact(stderr, token))
	}

	// A checkout failure cannot undo publication. Never report it as a failed push.
	if _, err := runGit(ctx, dir, nil, "cat-file", "-e", string(next)+"^{commit}"); err == nil {
		_, _ = runGit(ctx, dir, nil, "update-ref", "refs/remotes/origin/"+branch, string(next))
		_, _ = runGit(ctx, dir, nil, "reset", "--hard", string(next))
	}
	return nil
}
