package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// environment_variables travel on the sync record (envContent), which Arcane
// merges into every sync, including the one it runs during create. Writing them
// to the project afterwards left the first deploy without them.

func TestGitOpsSyncUpdate_EnvironmentVariablesSentOnSync(t *testing.T) {
	plan := renameGitOpsSyncModel("old")
	plan.EnvironmentVariables = types.MapValueMust(types.StringType, map[string]attr.Value{"A": types.StringValue("1")})

	fake := &fakeGitOpsSyncPreDeploy{}
	updateGitOpsSyncPreDeploy(t, fake, plan, renameGitOpsSyncModel("old"))

	if got := fake.lastPut["envContent"]; got != "A=1" {
		t.Errorf("update body envContent: got %v, want %q", got, "A=1")
	}
}

func TestGitOpsSyncUpdate_EnvironmentVariablesRemovalClears(t *testing.T) {
	state := renameGitOpsSyncModel("old")
	state.EnvironmentVariables = types.MapValueMust(types.StringType, map[string]attr.Value{"A": types.StringValue("1")})

	fake := &fakeGitOpsSyncPreDeploy{}
	updateGitOpsSyncPreDeploy(t, fake, renameGitOpsSyncModel("old"), state)

	if got, ok := fake.lastPut["envContent"]; !ok || got != "" {
		t.Errorf("update body envContent: got %v (present %v), want \"\" to clear", got, ok)
	}
}

func TestGitOpsSyncUpdate_EnvironmentVariablesUnchangedNotSent(t *testing.T) {
	m := types.MapValueMust(types.StringType, map[string]attr.Value{"A": types.StringValue("1")})
	plan, state := renameGitOpsSyncModel("old"), renameGitOpsSyncModel("old")
	plan.EnvironmentVariables, state.EnvironmentVariables = m, m
	plan.Branch = types.StringValue("release")

	fake := &fakeGitOpsSyncPreDeploy{}
	updateGitOpsSyncPreDeploy(t, fake, plan, state)

	if v, ok := fake.lastPut["envContent"]; ok {
		t.Errorf("update body carries envContent = %v although the variables did not change", v)
	}
}
