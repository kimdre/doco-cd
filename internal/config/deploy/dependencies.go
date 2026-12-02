package deploy

import (
	"fmt"
	"strings"
)

type dependencyKey struct {
	context string
	name    string
}

func dependencyKeyFor(c *Config, name string) dependencyKey {
	return dependencyKey{context: normalizeContextName(c.Context), name: name}
}

// indexConfigsByName maps each (context, name) pair to its config index.
// If a name occurs more than once, the first config wins.
// ValidateUniqueProjectNames reports such duplicates.
func indexConfigsByName(configs []*Config) map[dependencyKey]int {
	index := make(map[dependencyKey]int, len(configs))

	for i, c := range configs {
		key := dependencyKeyFor(c, c.Name)
		if _, ok := index[key]; !ok {
			index[key] = i
		}
	}

	return index
}

// WaitGraph returns, for each config index, the indexes of the configs that it must wait for.
// A config waits for its depends_on entries. If both configs are destroy deployments, the
// edge is reversed: the dependent is destroyed first. Names that are not in configs are
// ignored, so a dependency outside the current run counts as satisfied.
// It returns an error that wraps ErrInvalidDependency if the wait order has a cycle,
// because a cycle would block the run forever.
func WaitGraph(configs []*Config) ([][]int, error) {
	waits := dependencyGraph(configs, true)
	if cycle := findWaitCycle(waits); cycle != nil {
		return nil, cycleError(configs, cycle)
	}

	return waits, nil
}

func cycleError(configs []*Config, cycle []int) error {
	names := make([]string, len(cycle))
	for i, idx := range cycle {
		names[i] = configs[idx].Name
	}

	return fmt.Errorf("%w: dependency cycle: %s", ErrInvalidDependency, strings.Join(names, " -> "))
}

// dependencyGraph builds the graph of depends_on edges between config indexes.
// If reverseDestroy is true, edges between two destroy deployments are reversed.
func dependencyGraph(configs []*Config, reverseDestroy bool) [][]int {
	index := indexConfigsByName(configs)
	waits := make([][]int, len(configs))
	seen := make([]map[int]struct{}, len(configs))

	addWait := func(from, to int) {
		if from == to {
			return
		}

		if seen[from] == nil {
			seen[from] = make(map[int]struct{})
		}

		if _, ok := seen[from][to]; ok {
			return
		}

		seen[from][to] = struct{}{}
		waits[from] = append(waits[from], to)
	}

	for i, c := range configs {
		for _, dep := range c.DependsOn {
			j, ok := index[dependencyKeyFor(c, dep)]
			if !ok {
				continue
			}

			if reverseDestroy && c.Destroy.Enabled && configs[j].Destroy.Enabled {
				addWait(j, i)
			} else {
				addWait(i, j)
			}
		}
	}

	return waits
}

// ValidateDependencies checks the depends_on entries of configs. Names resolve within
// the same Docker context. It reports unknown names, self-references, duplicates, and
// cycles in the resulting wait order.
func ValidateDependencies(configs []*Config) error {
	return validateDependencies(configs, false)
}

func validateDependencies(configs []*Config, allowMissing bool) error {
	index := indexConfigsByName(configs)

	for _, c := range configs {
		seen := make(map[string]struct{}, len(c.DependsOn))

		for _, dep := range c.DependsOn {
			switch dep {
			case "":
				return fmt.Errorf("%w: %s: depends_on contains an empty name", ErrInvalidDependency, c.Name)
			case c.Name:
				return fmt.Errorf("%w: %s depends on itself", ErrInvalidDependency, c.Name)
			}

			if _, ok := seen[dep]; ok {
				return fmt.Errorf("%w: %s lists %s more than once", ErrInvalidDependency, c.Name, dep)
			}

			seen[dep] = struct{}{}

			if _, ok := index[dependencyKeyFor(c, dep)]; !ok && !allowMissing {
				return fmt.Errorf("%w: %s depends on unknown deployment %s in the same Docker context", ErrInvalidDependency, c.Name, dep)
			}
		}
	}

	// Check the plain depends_on graph first, so the result does not depend on destroy flags.
	// Then check the wait graph, because mixed destroy and deploy edges can form a new cycle.
	for _, reverseDestroy := range []bool{false, true} {
		if cycle := findWaitCycle(dependencyGraph(configs, reverseDestroy)); cycle != nil {
			return cycleError(configs, cycle)
		}
	}

	return nil
}

// findWaitCycle returns the config indexes of one cycle in waits, or nil if there is no cycle.
// The first index is repeated at the end of the result.
func findWaitCycle(waits [][]int) []int {
	const (
		unvisited = iota
		active
		finished
	)

	state := make([]int, len(waits))
	stack := make([]int, 0, len(waits))

	var visit func(int) []int

	visit = func(n int) []int {
		state[n] = active
		stack = append(stack, n)

		for _, next := range waits[n] {
			switch state[next] {
			case active:
				for i, idx := range stack {
					if idx == next {
						cycle := append([]int{}, stack[i:]...)

						return append(cycle, next)
					}
				}
			case unvisited:
				if cycle := visit(next); cycle != nil {
					return cycle
				}
			}
		}

		stack = stack[:len(stack)-1]
		state[n] = finished

		return nil
	}

	for n := range waits {
		if state[n] == unvisited {
			if cycle := visit(n); cycle != nil {
				return cycle
			}
		}
	}

	return nil
}
