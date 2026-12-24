"""用 Playwright 核对节点网络编辑和两种端口映射的请求内容。"""
import os
import sys

from playwright.sync_api import expect, sync_playwright


def check(page, base_url):
    node = dict(id="one", name="one", enabled=True, publicHost="old.test", lastSeen="0001",
                portStart=11000, portEnd=12000, freePorts=1001, cpuMillis=1000, memoryMiB=512,
                maxWorkloads=2, usedCpuMillis=0, usedMemoryMiB=0, usedSlots=0)
    group = dict(id="pool", name="旧集群", revision=2, members=[dict(nodeId="one", priority=6, weight=2)])
    page.route("**/api/v1/**", lambda route: route.fulfill(json=[]))
    page.route("**/api/v1/clusters", lambda route: route.fulfill(json=[group]))
    page.route("**/api/v1/clusters/pool", lambda route: route.fulfill(status=409, json={}))
    page.route("**/api/v1/nodes/one/rotate-credential", lambda route: route.fulfill(json={"token": "example"}))
    page.route("**/api/v1/nodes", lambda route: route.fulfill(json=[node]) if route.request.method == "GET"
               else route.fulfill(status=503, json={}))
    page.route("**/api/v1/nodes/one", lambda route: route.fulfill(status=503, json={}))
    page.goto(base_url)
    page.get_by_role("navigation").get_by_text("节点", exact=True).click()
    page.get_by_role("button", name="网络设置").click()
    dialog = page.get_by_role("dialog")
    host = dialog.get_by_label("玩家连接地址")
    expect(host).to_have_value("old.test")
    host.fill("one.game.test")
    dialog.get_by_label("起始端口").fill("11111")
    with page.expect_request("**/api/v1/nodes/one") as patch:
        dialog.get_by_text("保存网络设置").click()
    assert patch.value.method == "PATCH"
    assert patch.value.post_data_json == dict(publicHost="one.game.test", portStart=11111, portEnd=12000)
    expect(dialog.get_by_role("alert")).to_contain_text("结果未确认")
    expect(dialog.get_by_role("alert")).not_to_contain_text("凭证")
    page.keyboard.press("Escape")

    # 创建节点响应丢失后，凭证无法从节点列表取回。
    page.get_by_text("＋ 新建节点").click()
    expect(host).to_have_value("")
    host.fill("two.game.test")
    dialog.get_by_label("名称", exact=True).fill("two")
    dialog.get_by_role("button", name="创建节点").click()
    expect(dialog.get_by_role("alert")).to_contain_text("凭证丢失")
    page.keyboard.press("Escape")
    page.get_by_role("button", name="换发凭证").click()
    with page.expect_request("**/api/v1/nodes/one/rotate-credential") as rotate:
        dialog.get_by_text("确认操作").click()
    assert rotate.value.method == "POST"
    expect(page.get_by_label("新节点凭证").locator("code")).to_have_text("example")
    expect(page.get_by_text("＋ 新建节点")).to_be_disabled()
    expect(page.get_by_role("button", name="换发凭证")).to_be_disabled()
    page.get_by_text("已保存，关闭").click()
    expect(page.get_by_label("新节点凭证")).not_to_be_visible()
    expect(page.get_by_text("＋ 新建节点")).to_be_enabled()

    page.get_by_role("navigation").get_by_text("集群", exact=True).click()
    page.get_by_text("编辑集群", exact=True).click()
    expect(dialog.get_by_label("one")).to_be_checked()
    expect(dialog.get_by_label("优先级")).to_have_value("6")
    expect(dialog.get_by_label("权重")).to_have_value("2")
    dialog.get_by_label("权重").fill("5")
    dialog.get_by_label("名称", exact=True).fill("新集群")
    with page.expect_request("**/api/v1/clusters/pool") as edit:
        dialog.get_by_text("保存集群").click()
    assert edit.value.method == "PUT"
    assert edit.value.post_data_json == dict(
        name="新集群", members=[dict(nodeId="one", priority=6, weight=5)], expectedRevision=2)
    expect(dialog.get_by_role("alert")).to_contain_text("其他管理员")
    page.keyboard.press("Escape")

    page.get_by_role("navigation").get_by_text("工作负载", exact=True).click()
    for mode, expected in [("same", dict(samePort=True, containerPort=0)), ("fixed", dict(containerPort=5123))]:
        page.get_by_text("＋ 新建工作负载").click()
        dialog.get_by_label("名称", exact=True).fill(mode)
        dialog.get_by_label("调度目标").select_option("node:one")
        dialog.get_by_label("容器镜像").fill("test@sha256:" + "a" * 64)
        dialog.get_by_label("端口映射").select_option(mode)
        if mode == "fixed":
            dialog.get_by_label("容器端口", exact=True).fill("5123")
        with page.expect_request(lambda r: r.method == "POST" and r.url.endswith("/workloads")) as create:
            dialog.get_by_role("button", name="创建工作负载").click()
        assert create.value.post_data_json["ports"] == [dict(expected, protocol="tcp", hostPort=0)]
        expect(dialog).not_to_be_visible()


if __name__ == "__main__":
    with sync_playwright() as playwright, playwright.chromium.launch(channel=os.getenv("PLAYWRIGHT_CHANNEL")) as browser:
        check(browser.new_page(), sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:4173")
        print("节点网络设置、凭证换发、集群编辑冲突与端口映射回归通过")
