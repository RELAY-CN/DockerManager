"""用 Playwright 对正在运行的面板预览执行会话回归，API 响应在浏览器内模拟。"""
import os
import sys

from playwright.sync_api import expect, sync_playwright


def _hold_refresh(page):
    held = []
    page.route("**/api/v1/clusters", lambda route: held.append(route), times=1)
    with page.expect_request("**/api/v1/clusters"):
        page.get_by_role("button", name="刷新", exact=True).click()
    expect(page.get_by_role("button", name="刷新中…")).to_be_disabled()
    return held[0]


def _release_refresh(page, route, status):
    with page.expect_request_finished(lambda req: req.url.endswith("/clusters")):
        route.fulfill(status=status, json=[] if status == 200 else {"error": "旧会话已结束"})
    # 等待浏览器处理响应并提交 Vue 渲染，再断言当前页面。
    page.evaluate("new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))")


def check(page, base_url):
    """验证退出失败、成功退出及重新登录后，页面始终对应当前会话。"""
    page.route("**/api/v1/**", lambda route: route.fulfill(json=[] if route.request.method == "GET" else {}))
    page.goto(base_url)
    logout = page.get_by_role("button", name="退出登录")
    login = page.get_by_role("heading", name="登录控制面板")

    page.route("**/api/v1/session", lambda route: route.fulfill(status=503, json={"error": "退出失败"}), times=1)
    logout.click()
    expect(page.get_by_role("alert")).to_contain_text("退出失败")
    expect(logout).to_be_enabled()

    old_request = _hold_refresh(page)
    logout.click()
    expect(login).to_be_visible()
    _release_refresh(page, old_request, 200)
    expect(login).to_be_visible()

    def sign_in():
        page.get_by_label("管理员密钥").fill("panel-test")
        page.get_by_role("button", name="登录", exact=True).click()
        expect(logout).to_be_enabled()

    sign_in()
    old_request = _hold_refresh(page)
    logout.click()
    sign_in()
    current_request = _hold_refresh(page)
    _release_refresh(page, old_request, 401)
    expect(logout).to_be_enabled()
    expect(page.get_by_role("button", name="刷新中…")).to_be_disabled()
    expect(page.get_by_role("alert")).to_have_count(0)
    _release_refresh(page, current_request, 200)
    expect(page.get_by_role("button", name="刷新", exact=True)).to_be_enabled()


if __name__ == "__main__":
    with sync_playwright() as playwright, playwright.chromium.launch(channel=os.getenv("PLAYWRIGHT_CHANNEL")) as browser:
        check(browser.new_page(), sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:4173")
        print("面板退出、延迟刷新和重新登录回归通过")
