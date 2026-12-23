export class AgcClient {
  constructor({ agcUrl, agcToken, fetchImpl = fetch }) {
    this.baseUrl = agcUrl;
    this.token = agcToken;
    this.fetch = fetchImpl;
    this.session = null;
  }

  cookieHeader() { return this.session ?? ''; }

  async login() {
    const resp = await this.fetch(`${this.baseUrl}/admin/api/login`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Origin: this.baseUrl },
      body: JSON.stringify({ token: this.token }),
    });
    if (!resp.ok) throw new Error(`Agent Computer login failed: HTTP ${resp.status}`);
    const cookie = (resp.headers.getSetCookie?.() ?? []).find((c) => c.startsWith('session='));
    if (!cookie) throw new Error('Agent Computer login returned no session cookie');
    this.session = cookie.split(';')[0];
  }

  async request(method, path, body, retried = false) {
    if (!this.session) await this.login();
    const resp = await this.fetch(`${this.baseUrl}${path}`, {
      method,
      headers: { Cookie: this.session, Origin: this.baseUrl, ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}) },
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
    if (resp.status === 401 && !retried) {
      this.session = null;
      return this.request(method, path, body, true);
    }
    return resp;
  }

  async computer() {
    const resp = await this.request('GET', '/admin/api/containers');
    if (!resp.ok) throw new Error(`list containers failed: HTTP ${resp.status}`);
    const list = await resp.json();
    return list[0] ?? null;
  }

  async wake(id) {
    const resp = await this.request('POST', `/admin/api/containers/${id}/wake`);
    if (resp.status !== 204) {
      const text = await resp.text();
      throw new Error(`wake failed: HTTP ${resp.status} ${text}`);
    }
  }
}
