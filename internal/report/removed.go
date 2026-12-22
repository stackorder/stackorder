package report

import (
	v1 "github.com/stackorder/stackorder/api/v1"
)

const removingStackURL = "https://docs.stackorder.io/guide/concepts#removing-a-stack"

func removedSection(removed []v1.RemovedStack) string {
	if len(removed) == 0 {
		return ""
	}
	items := make([]string, 0, len(removed))
	for _, r := range removed {
		items = append(items, removedItem(r))
	}
	return "**Removed stacks**\n\n" +
		"The head commit's graph no longer lists these stacks of the default branch, so Stackorder plans none of them unless this pull request's `stackorder.yaml` stops discovering one that the default branch's configuration still finds affected. " +
		"Deleting this directory does not destroy these resources. After the merge each one leaves the stack lists, and one whose resource list is not empty stays under " +
		"\"Removed, resources left\" on the repository page until someone acknowledges it. " +
		"A renamed or moved stack shows here as removed and in the plan as a new stack. See " + link("Removing a stack", removingStackURL) + ".\n\n" +
		bulletList(items, maxListItems) + "\n"
}

func removedItem(r v1.RemovedStack) string {
	item := code(clip(r.Key, maxItemBytes)) + ": "
	if r.Resources == nil {
		item += "no resource list recorded"
	} else {
		item += plural(*r.Resources, "resource") + " in its last recorded resource list"
	}
	if r.State != nil {
		item += ", state in " + code(clip("s3://"+r.State.Bucket+"/"+r.State.Key, maxItemBytes))
		if r.State.Endpoint != "" {
			item += " at " + code(clip(r.State.Endpoint, maxItemBytes))
		}
	}
	return item + "."
}
