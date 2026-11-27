package git

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

func runGitCmd(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	output, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func GetCurrentBranch() (string, error) {
	return runGitCmd("branch", "--show-current")
}

func HasUncommittedChanges() (bool, error) {
	output, err := runGitCmd("status", "--porcelain")
	if err != nil {
		return false, err
	}
	return len(output) > 0, nil
}

func FetchBranch(branch string) error {
	_, err := runGitCmd("fetch", "origin", branch)
	return err
}

func CheckoutBranch(branch string) error {
	_, err := runGitCmd("checkout", branch)
	return err
}

func PullBranch(branch string) error {
	_, err := runGitCmd("pull", "origin", branch)
	return err
}

func PushBranch(branch string) error {
	_, err := runGitCmd("push", "origin", branch)
	return err
}

func MergeBranch(branch string) (bool, error) {
	output, err := runGitCmd("merge", "--no-ff", branch)
	if err != nil {
		if strings.Contains(output, "CONFLICT") || strings.Contains(err.Error(), "CONFLICT") {
			return true, fmt.Errorf("%s", output)
		}
		return false, err
	}
	return false, nil
}

func HasRemoteChanges(branch string) (bool, error) {
	_, behind, err := GetAheadBehind(branch)
	if err != nil {
		return false, err
	}

	return behind > 0, nil
}

// HasUnPushedCommits 判断本地分支是否存在尚未推送至远程的提交（远程不存在该分支时，视为存在未推送提交）
func HasUnPushedCommits(branch string) (bool, error) {
	ahead, _, err := GetAheadBehind(branch)
	if err != nil {
		// 远程无该分支（首次推送）或 fetch 失败时，依据远程分支是否存在来判断
		if !hasRemoteBranch(branch) {
			return true, nil
		}
		return false, err
	}

	return ahead > 0, nil
}

// GetAheadBehind 返回本地分支相对远程同名分支的领先/落后提交数
func GetAheadBehind(branch string) (ahead, behind int, err error) {
	if err := FetchBranch(branch); err != nil {
		return 0, 0, fmt.Errorf("拉取远程分支失败:%w", err)
	}

	output, err := runGitCmd("rev-list", "--left-right", "--count", branch+"...origin/"+branch)
	if err != nil {
		return 0, 0, err
	}

	fields := strings.Fields(output)
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("解析领先/落后提交数量失败:%s", output)
	}

	ahead, err = strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, fmt.Errorf("解析领先提交数量失败:%w", err)
	}

	behind, err = strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, fmt.Errorf("解析落后提交数量失败:%w", err)
	}

	return ahead, behind, nil
}

func hasRemoteBranch(branch string) bool {
	_, err := runGitCmd("rev-parse", "--verify", "origin/"+branch)
	return err == nil
}
