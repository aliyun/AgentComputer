import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

from dotenv import load_dotenv
from playwright.sync_api import sync_playwright

EXAMPLE_DIR = Path(__file__).resolve().parent
COMPUTER_STATE_DIR = "/var/lib/agentcomputer/computer"


def required_env(name: str) -> str:
    value = os.getenv(name)
    if not value:
        raise RuntimeError(f"请在 .env 中设置 {name}")
    return value


class NoRedirect(HTTPRedirectHandler):
    # 不把 API 凭据转发给重定向目标。
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def read_file(api_url: str, api_token: str, path: str) -> str:
    request = Request(
        f"{api_url.rstrip('/')}/api/v1/file/read_file",
        data=json.dumps({"path": path, "encoding": "utf-8"}).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {api_token}",
            "Content-Type": "application/json",
        },
        method="POST",
    )
    # Plain HTTP is only for the local tunnel, not for a configured forward proxy.
    proxy = ProxyHandler({} if request.type == "http" else None)
    try:
        with build_opener(proxy, NoRedirect()).open(request, timeout=30) as response:
            result = json.load(response)
    except HTTPError as error:
        raise RuntimeError(f"read_file 读取 {path} 失败：HTTP {error.code}") from None
    except URLError as error:
        raise RuntimeError(f"无法连接 Agent Computer 文件 API：{error.reason}") from None
    if not isinstance(result, dict) or result.get("success") is not True:
        raise RuntimeError(f"read_file 读取 {path} 失败")
    data = result.get("data")
    if not isinstance(data, dict) or not isinstance(data.get("content"), str):
        raise RuntimeError(f"read_file 未返回 {path} 的文件内容")
    return data["content"]


def main() -> None:
    load_dotenv(EXAMPLE_DIR / ".env")
    api_url = required_env("AGENT_COMPUTER_API_URL")
    api_token = required_env("AGENT_COMPUTER_API_TOKEN")
    cdp_url = required_env("AGENT_COMPUTER_CDP_URL")
    screenshot = EXAMPLE_DIR / Path(os.getenv("SCREENSHOT_PATH", "example.png")).expanduser()

    api_endpoint = urlsplit(api_url)
    if api_endpoint.scheme != "https" and not (
        api_endpoint.scheme == "http" and api_endpoint.hostname in {"127.0.0.1", "::1", "localhost"}
    ):
        raise RuntimeError("文件 API 必须使用 HTTPS，或通过回环地址使用 HTTP")
    if urlsplit(cdp_url).scheme not in {"https", "wss"}:
        raise RuntimeError("CDP 地址必须使用 HTTPS 或 WSS")

    browser_token = read_file(api_url, api_token, f"{COMPUTER_STATE_DIR}/api-token").strip()
    certificate = read_file(api_url, api_token, f"{COMPUTER_STATE_DIR}/ca.crt")
    with TemporaryDirectory() as directory:
        ca_cert = Path(directory) / "ca.crt"
        ca_cert.write_text(certificate, encoding="utf-8")
        os.environ["NODE_EXTRA_CA_CERTS"] = str(ca_cert)
        with sync_playwright() as playwright:
            browser = playwright.chromium.connect_over_cdp(
                cdp_url,
                headers={"Authorization": f"Bearer {browser_token}"},
                timeout=120_000,
            )
            try:
                page = browser.new_page()
                response = page.goto("https://example.com", wait_until="domcontentloaded", timeout=30_000)
                if response is None or not response.ok:
                    raise RuntimeError("示例页面未成功加载")
                page.screenshot(path=screenshot, full_page=True)
                print(f"页面标题：{page.title()}")
                print(f"截图已保存：{screenshot}")
            finally:
                browser.close()


if __name__ == "__main__":
    main()
