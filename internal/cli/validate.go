package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"league.dev/merge-gatekeeper/internal/github"
	"league.dev/merge-gatekeeper/internal/ticker"
	"league.dev/merge-gatekeeper/internal/validators"
	"league.dev/merge-gatekeeper/internal/validators/status"
)

const defaultSelfJobName = "merge-gatekeeper"

// These variables will be set by command line flags.
var (
	ghRepo                       string // e.g) EverlongProject/merge-gatekeeper
	ghRef                        string
	timeoutSecond                uint
	validateInvalSecond          uint
	successConfirmationPolls     uint
	selfJobName                  string
	ignoredJobs                  string
	requiredContexts             string
	ignoreDynamicGitHubWorkflows bool
	shortConfirmationContexts    string
	shortConfirmationPolls       uint
)

func validateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate other github actions job",
		PreRun: func(cmd *cobra.Command, args []string) {
			str := os.Getenv("GITHUB_REPOSITORY")
			if len(str) != 0 {
				ghRepo = str
			}
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			owner, repo := ownerAndRepository(ghRepo)
			if len(owner) == 0 || len(repo) == 0 {
				return fmt.Errorf("github owner or repository is empty. owner: %s, repository: %s", owner, repo)
			}

			statusValidator, err := status.CreateValidator(github.NewClient(ctx, ghToken),
				status.WithSelfJob(selfJobName),
				status.WithGitHubOwnerAndRepo(owner, repo),
				status.WithGitHubRef(ghRef),
				status.WithIgnoredJobs(ignoredJobs),
				status.WithRequiredContexts(requiredContexts),
				status.WithShortConfirmationContexts(shortConfirmationContexts),
				status.WithIgnoreDynamicGitHubWorkflows(ignoreDynamicGitHubWorkflows),
			)
			if err != nil {
				return fmt.Errorf("failed to create validator: %w", err)
			}

			cmd.SilenceUsage = true
			return doValidateCmd(ctx, cmd, statusValidator)
		},
	}

	cmd.PersistentFlags().StringVarP(&selfJobName, "self", "s", defaultSelfJobName, "set self job name")

	cmd.PersistentFlags().StringVarP(&ghRepo, "repo", "r", "", "set github repository")

	cmd.PersistentFlags().StringVar(&ghRef, "ref", "", "set ref of github repository. the ref can be a SHA, a branch name, or tag name")
	cmd.MarkPersistentFlagRequired("ref")

	cmd.PersistentFlags().UintVar(&timeoutSecond, "timeout", 600, "set validate timeout second")
	cmd.PersistentFlags().UintVar(&validateInvalSecond, "interval", 10, "set validate interval second")
	cmd.PersistentFlags().UintVar(&successConfirmationPolls, "success-confirmation-polls", 0, "set additional successful polls required after first green")

	cmd.PersistentFlags().StringVarP(&ignoredJobs, "ignored", "i", "", "set ignored jobs (comma-separated list)")
	cmd.PersistentFlags().StringVar(&requiredContexts, "required-contexts", "", "set statuses or check runs that must exist before success (comma-separated list)")
	cmd.PersistentFlags().StringVar(&shortConfirmationContexts, "short-confirmation-contexts", "", "set statuses or check runs whose presence selects short-confirmation-polls (comma-separated list)")
	cmd.PersistentFlags().UintVar(&shortConfirmationPolls, "short-confirmation-polls", 0, "set additional successful polls required after first green when a short confirmation context is present")
	cmd.PersistentFlags().BoolVar(&ignoreDynamicGitHubWorkflows, "ignore-dynamic-github-workflows", true, "ignore check runs from GitHub-managed dynamic workflows")

	return cmd
}

func ownerAndRepository(str string) (owner string, repo string) {
	sp := strings.Split(str, "/")
	switch len(sp) {
	case 0:
		return "", ""
	case 1:
		return sp[0], ""
	case 2:
		return sp[0], sp[1]
	default:
		return sp[0], strings.Join(sp[1:], "/")
	}
}

func debug(logger logger, name string) func() {
	logger.Printf("Start processing %s....\n", name)
	return func() {
		logger.Printf("Finish %s processing.\n", name)
	}
}

func doValidateCmd(ctx context.Context, logger logger, vs ...validators.Validator) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSecond)*time.Second)
	defer cancel()

	if successConfirmationPolls == ^uint(0) {
		return fmt.Errorf("success-confirmation-polls is too large")
	}
	if shortConfirmationPolls > successConfirmationPolls {
		return fmt.Errorf("short-confirmation-polls (%d) must not be greater than success-confirmation-polls (%d)", shortConfirmationPolls, successConfirmationPolls)
	}

	invalT := ticker.NewInstantTicker(time.Duration(validateInvalSecond) * time.Second)
	defer invalT.Stop()

	requiredSuccessPolls := successConfirmationPolls + 1
	var consecutiveSuccessPolls uint

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-invalT.C():
			var successCnt, shortCnt int
			for _, v := range vs {
				ok, short, err := validate(ctx, v, logger)
				if err != nil {
					return err
				}
				if ok {
					successCnt++
				}
				if short {
					shortCnt++
				}
			}
			if successCnt != len(vs) {
				consecutiveSuccessPolls = 0
				logger.PrintErrln("")
				logger.PrintErrln("  WARNING: Validation is yet to be completed. This is most likely due to some other jobs still running.")
				logger.PrintErrf("           Waiting for %d seconds before retrying.\n\n", validateInvalSecond)
				break
			}

			// The short confirmation applies only when every validator reports it.
			required := requiredSuccessPolls
			if len(vs) != 0 && shortCnt == len(vs) {
				required = shortConfirmationPolls + 1
			}
			consecutiveSuccessPolls++
			if consecutiveSuccessPolls < required {
				remaining := required - consecutiveSuccessPolls
				logger.Println("")
				logger.Printf("All validations are currently successful; waiting for %d additional successful poll(s) before completing.\n", remaining)
				continue
			}

			logger.Println("All validations were successful!")
			return nil
		}
	}
}

// shortConfirmer is a status that can report a short confirmation context.
type shortConfirmer interface {
	ShortConfirmation() bool
}

// validate reports whether the validator passed and whether its status allows
// the short confirmation. A status that does not implement shortConfirmer never
// allows it.
func validate(ctx context.Context, v validators.Validator, logger logger) (ok bool, short bool, err error) {
	defer debug(logger, "validator: "+v.Name())()

	st, err := v.Validate(ctx)
	if err != nil {
		return false, false, fmt.Errorf("validation failed, err: %v", err)
	}

	logger.Println(st.Detail())

	if sc, isShortConfirmer := st.(shortConfirmer); isShortConfirmer && sc.ShortConfirmation() {
		short = true
	}
	return st.IsSuccess(), short, nil
}
