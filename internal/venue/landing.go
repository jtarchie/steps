package venue

import "context"

type landingKey struct{}

// WithLanding has judge asked before any file a worker made is copied to this machine, a pipe between two workers included (steps#412); its error is the copy's. A local: worker's files are here already, so they are never asked about.
func WithLanding(ctx context.Context, judge func(ctx context.Context, what string) error) context.Context {
	return context.WithValue(ctx, landingKey{}, judge)
}

func mayLand(ctx context.Context, worker Worker, what string) error {
	judge, _ := ctx.Value(landingKey{}).(func(context.Context, string) error)
	if judge == nil || worker.Scheme == SchemeLocal {
		return nil
	}

	return judge(ctx, what+" from worker "+worker.Address())
}
