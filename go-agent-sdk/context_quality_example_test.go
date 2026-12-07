package agent_test

import (
	"context"
	"fmt"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// This example uses explicitly human-authored candidates, not model output.
func ExampleValidateContextSummary() {
	original := agent.Message{ID: "source-1", Role: "user", Text: "预算上限为120元；未经批准不得付款。"}
	input := agent.CompactionInput{
		Snapshot: agent.ContextSnapshot{Messages: []agent.Message{original}},
		Messages: []agent.Message{original}, SourceMessageIDs: []agent.MessageID{original.ID},
		SummaryGeneration: 1,
	}
	quality := agent.SummaryQualityPolicy{
		RequireSourceCoverage: true,
		RequiredFacts:         []agent.SummaryFact{{ID: "limit-and-approval", SourceMessageIDs: []agent.MessageID{original.ID}, ExactText: original.Text}},
	}
	candidate := agent.ContextSummary{SchemaVersion: 1, Summary: original.Text,
		References: []agent.ContextReference{{MessageID: original.ID}}}
	err := agent.ValidateContextSummary(context.Background(), input, candidate, quality, nil)
	fmt.Println("complete fact accepted:", err == nil)
	candidate.Summary = "预算上限为1200元；未经批准不得付款。"
	err = agent.ValidateContextSummary(context.Background(), input, candidate, quality, nil)
	fmt.Println("changed amount rejected:", err != nil)
	fmt.Println("default estimator:", agent.DescribeTokenEstimator(agent.ByteTokenEstimator{}, "main").Kind)
	// Output:
	// complete fact accepted: true
	// changed amount rejected: true
	// default estimator: heuristic
}
