package provider

import (
	"context"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type Attempt struct {
	Provider  string
	AccountID string
	Result    SubmitResult
}

type MultiResult struct {
	SubmitResult

	Attempts  []Attempt
	Leftovers []outcome.PlacementContext
}

func SubmitAcross(ctx context.Context, request SubmitRequest, candidates []Client) MultiResult {
	var out MultiResult
	observations := make([]outcome.Observation, 0, len(candidates))
	for _, candidate := range candidates {
		result := attempt(ctx, request, candidate)
		out.Attempts = append(out.Attempts, Attempt{
			Provider: candidate.Provider(), AccountID: candidate.AccountID(), Result: result,
		})
		if result.Leftover.Named() {
			out.Leftovers = append(out.Leftovers, result.Leftover)
		}
		if result.Accepted() {
			out.SubmitResult = result
			return out
		}
		observations = append(observations, result.Observation)
	}
	out.Observation = outcome.ReduceSubmitObservations(observations)
	return out
}

func attempt(ctx context.Context, request SubmitRequest, candidate Client) SubmitResult {
	if ctx.Err() != nil {
		scope := outcome.PlacementContext{Provider: candidate.Provider(), AccountID: candidate.AccountID()}
		return SubmitResult{Observation: outcome.TransientError(scope, "the submit was cancelled before this provider")}
	}
	return candidate.Submit(ctx, request.Clone())
}
