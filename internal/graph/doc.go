// Package graph is the pure dependency resolution algorithm of stackorder.
// Given the graph of one repository at one commit and the paths a change
// touched, it computes the affected stacks, why each one is affected, the
// waves they apply in and the GitHub Actions matrix that runs them. It does
// no I/O and no logging; inputs are api/v1 values and so are outputs.
//
// # Edge direction
//
// Every edge points from the dependent node to the node it depends on, as in
// api/v1. An edge From A To B means A depends on B (depends_on), A reads the
// state of B (reads_state) or A uses module B (uses_module). B therefore
// applies before A, and a change to B propagates to A. Dependents are found
// by following edges backwards, dependencies by following them forwards, and
// for every ordering edge between two scheduled stacks
//
//	wave(edge.To) < wave(edge.From)
//
// # Resolution
//
// Resolve runs the five steps of the design document:
//
//  1. Directly changed stacks. Each changed path that survives the ignore
//     globs belongs to the deepest non-external stack directory enclosing it,
//     so a change in a nested stack never affects the stack around it
//     through its directory. Every instance of that directory is affected. A
//     changed path equal to one of a stack's WatchPaths (a backend config
//     file, var file, symbolic link or link target that its own directory
//     does not own, such as one outside it or inside a nested stack)
//     affects that stack too, and so does a changed version file
//     (.terraform-version, .opentofu-version or .tool-versions) in a parent
//     of a stack directory whose stack configures no tool_version, unless
//     the stack's VersionFile, its nearest version file even when that names
//     no version, is nearer (config.VersionFileAffects). A changed path that
//     matches one of a stack's WatchGlobs, the doublestar globs of its watch
//     setting, affects that stack unless the path is in its own directory,
//     even a path the head commit deletes. All of these carry the reason
//     watch_path. Paths
//     with a ".terraform" segment are ignored. A changed path is also taken
//     to change everything under it, so the gitlink path git reports for a
//     submodule whose commit changed affects every stack directory and
//     watched file inside the submodule, and every stack with a watch glob
//     whose leading directories without glob characters hold the gitlink.
//  2. Module-affected stacks. Each changed path also belongs to the deepest
//     local module directory enclosing it, and changes every local module
//     directory under it; every stack that reaches such a module over
//     uses_module edges, through any number of nested modules,
//     is affected. Git and registry modules have no directory in the
//     repository and never match: their consumers change only when they bump
//     the pinned ref, which is a change to the consumer itself.
//     Every schedulable stack named in Input.Applied, the stacks the change
//     has already applied, is affected too, whatever the changed paths say,
//     so a change that reverts an applied stack still plans it. An applied
//     key that is no schedulable stack of the graph is named in a warning.
//  3. Propagation. When propagate.dependents is enabled, every stack with a
//     depends_on or reads_state edge to an affected stack is affected,
//     transitively. External stacks never propagate.
//  4. Ordering. The affected stacks are layered by longest path over their
//     depends_on and reads_state edges; edges to unaffected or external
//     stacks are dropped. A cycle fails the resolution with ErrCycle.
//  5. Cross-repo. External stacks with an ordering edge to a scheduled stack
//     are listed in ResolveResponse.External and never scheduled.
//
// A local stack whose key path or Path is not a canonical repository relative
// directory, such as "../x", "./x" or "/x", is never scheduled and is named in
// a warning, so no matrix entry points outside the checkout.
//
// A non-empty Input.Requested narrows the scheduled set to the requested
// stacks. Requested stacks that are affected keep their reasons; the others
// are added with the reason "requested". The relative order of two scheduled
// stacks is preserved even when the path between them runs through an
// affected stack that was not requested.
//
// # Reasons and Via
//
// Reasons are deduplicated and always ordered changed, watch_path, module,
// reads_state, dependent, requested, applied. Via is the sorted set of node keys the
// change reached the stack through: the affected modules the stack reaches
// over uses_module edges, and the affected stacks it has a depends_on or
// reads_state edge to.
//
// # Environments
//
// A stack runs under the environment config.Resolve computes from
// Input.Config and the stack's Config for the instance its key names when
// that environment is configured (an instance override, the stack's
// environment or an environments entry), else Stack.Environment, else the
// fallback config.Resolve computes. A stack left under
// v1.DefaultEnvironment without a configured environment is warned about.
// The configuration the caller passes therefore decides, not the
// environment the runner computed from the change's own stackorder.yaml.
//
// # Cycles
//
// A cycle is spelled as the keys along it in edge direction, starting and
// ending at its smallest key: [a b c a] means a depends on b, b on c and c on
// a, and [a a] is a self-loop. One cycle is reported per strongly connected
// component, and cycles are sorted.
//
// # Determinism
//
// Every output is sorted: stacks by key within a wave, waves in order, and
// keys, warnings, cycles and external dependents lexicographically. The same
// graph and input always produce byte-identical JSON and DOT.
package graph
