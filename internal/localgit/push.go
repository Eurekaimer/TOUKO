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
// that checkout. A push whose candidate already descends from the expected base
// proves fast-forward locally and sends the exact expected old head as a Git
// lease, so the branch check and object transfer share one network round trip.
// Otherwise it falls back to a pre-push head check and a non-force push.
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
	ctx, err := withNetworkProxy(ctx, remote)
	if err != nil {
		return err
	}
	// A lease only authorizes a non-force update when the expected old head is
	// present locally and is an ancestor of the candidate; anything else keeps
	// the explicit pre-push check and the server's fast-forward rule.
	leased := expectedOld != "" && localAncestor(ctx, dir, expectedOld, next)
	if !leased && expectedOld != "" {
		head, err := RemoteHead(ctx, dir, remote, branch, token)
		if err != nil {
			return err
		}
		if head != expectedOld {
			return &domain.ConflictError{Base: expectedOld, Remote: head, Reason: "head_changed"}
		}
	}
	// Gallery images are already compressed; skip expensive delta searches.
	args := []string{"-c", "pack.compression=1", "-c", "pack.window=0"}
	if token != "" {
		args = append(args, "-c", "credential.helper=", "-c", "credential.helper="+credentialHelper)
	}
	args = append(args, "push", "--progress")
	if leased {
		args = append(args, "--force-with-lease="+ref+":"+string(expectedOld))
	}
	args = append(args, "--", remote, string(next)+":"+ref)
	stderr, err := runNetwork(ctx, dir, token, false, networkIdleSeconds, networkAttempts, args...)
	if err != nil {
		if leased {
			head, readErr := RemoteHead(ctx, dir, remote, branch, token)
			if readErr == nil {
				switch head {
				case next:
					// The transfer may have finished after the client reported a
					// stall; the exact candidate is published, so treat it as done.
					err = nil
				case expectedOld:
					return fmt.Errorf("git push: %w: %s", err, redact(stderr, token))
				default:
					return &domain.ConflictError{Base: expectedOld, Remote: head, Reason: "head_changed"}
				}
			}
		}
		if err != nil {
			return fmt.Errorf("git push: %w: %s", err, redact(stderr, token))
		}
	}

	// A checkout failure cannot undo publication. Never report it as a failed push.
	// update-ref rejects a candidate Git does not hold, so the reset only runs
	// after the commit object is present and the tracking ref moved.
	if _, err := runGit(ctx, dir, nil, "update-ref", "refs/remotes/origin/"+branch, string(next)); err == nil {
		_, _ = runGit(ctx, dir, nil, "reset", "--hard", string(next))
	}
	return nil
}

// localAncestor proves the candidate fast-forwards from expectedOld without a
// network read. A missing expected object or shallow boundary fails closed.
func localAncestor(ctx context.Context, dir string, ancestor, descendant domain.RepositoryHead) bool {
	if ctx.Err() != nil {
		return false
	}
	_, err := runGit(ctx, dir, nil, "merge-base", "--is-ancestor", string(ancestor), string(descendant))
	return err == nil
}
