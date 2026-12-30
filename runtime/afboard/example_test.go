package afboard_test

import (
	"fmt"
	"time"

	"github.com/omniaura/agentflow/runtime/afboard"
)

func Example() {
	now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	tasks := []afboard.Task{{ID: "design"}, {ID: "build"}}
	blockers := afboard.Blockers{"build": {"design"}}

	fmt.Println("design after build:", blockers.Check("design", "build"))
	fmt.Println("ready:", afboard.Ready(tasks, blockers, now)[0].ID)

	// The first agent claims the design; a second one is refused.
	claim, _ := afboard.DefaultLease.Take(tasks[0], false, "agent-1", now, time.Hour)
	tasks[0].State, tasks[0].Claim = afboard.Started, claim
	_, err := afboard.DefaultLease.Take(tasks[0], false, "agent-2", now, 0)
	fmt.Println("second claim:", err)

	// The first agent crashes. After an hour the design is ready again.
	fmt.Println("later:", afboard.Ready(tasks, blockers, now.Add(time.Hour))[0].ID)

	// Finishing the design frees the build.
	tasks[0].State = afboard.Finished
	fmt.Println("then:", afboard.Ready(tasks, blockers, now)[0].ID)

	// Output:
	// design after build: that blocker already waits on this task
	// ready: design
	// second claim: the task is already being worked on
	// later: design
	// then: build
}
