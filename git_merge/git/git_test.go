package git

import "testing"

func TestGetCurrentBranch(t *testing.T) {
	currentBranch, err := GetCurrentBranch()
	if err != nil {
		t.Errorf("❌ 获取当前分支失败: %v", err)
	}
	t.Logf("✅ 当前分支:%s", currentBranch)
}

func TestHasRemoteChanges(t *testing.T) {
	branch, err := GetCurrentBranch()
	if err != nil {
		t.Fatalf("❌ 获取当前分支失败: %v", err)
	}

	hasChanges, err := HasRemoteChanges(branch)
	if err != nil {
		t.Errorf("❌ 检查远程变更失败: %v", err)
	}
	t.Logf("✅ 分支:%s 远程变更:%v", branch, hasChanges)
}

func TestHasUnPushedCommits(t *testing.T) {
	branch, err := GetCurrentBranch()
	if err != nil {
		t.Fatalf("❌ 获取当前分支失败: %v", err)
	}

	hasUnPushed, err := HasUnPushedCommits(branch)
	if err != nil {
		t.Errorf("❌ 检查未推送提交失败: %v", err)
	}
	t.Logf("✅ 分支:%s 未推送提交:%v", branch, hasUnPushed)

	ahead, behind, err := GetAheadBehind(branch)
	if err != nil {
		t.Errorf("❌ 获取领先/落后提交数失败: %v", err)
	}
	t.Logf("✅ 分支:%s 领先:%d 落后:%d", branch, ahead, behind)
}
