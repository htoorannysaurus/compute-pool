// Optional: reads a third account's Colab balance through the PC's Chrome (started with --remote-debugging-port), where that
// account is already signed in.
// Uses a hidden target: no tab, no window, nothing raised on the PC. It goes away when this script ends.
// Prints {"balance":..,"rate":..,"active":..} or exits 1 with a short reason. Never signs in anywhere.
const CDP = process.env.PC_CDP || 'http://127.0.0.1:9222'
const EMAIL = (process.env.COLAB_TERTIARY_EMAIL || 'account3@example.com').toLowerCase()
const fail = m => { console.error(m); process.exit(1) }
setTimeout(() => fail('timed out'), 40000)
const ver = await fetch(`${CDP}/json/version`, { signal: AbortSignal.timeout(5000) }).then(r => r.json()).catch(() => fail('PC browser not reachable'))
const ws = new WebSocket(ver.webSocketDebuggerUrl)
await new Promise((ok, no) => { ws.onopen = ok; ws.onerror = no }).catch(() => fail('PC browser refused the connection'))
let id = 0; const wait = new Map()
ws.onmessage = e => { const m = JSON.parse(e.data); if (m.id && wait.has(m.id)) { wait.get(m.id)(m); wait.delete(m.id) } }
const send = (method, params = {}, sessionId) => new Promise(ok => { const n = ++id; wait.set(n, ok); ws.send(JSON.stringify({ id: n, method, params, sessionId })) })
const made = await send('Target.createTarget', { url: 'about:blank', hidden: true })
if (made.error) fail('no hidden page: ' + made.error.message)   // never falls back to a visible tab
const targetId = made.result.targetId
const { result: { sessionId } } = await send('Target.attachToTarget', { targetId, flatten: true })
const js = async expression => (await send('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true }, sessionId)).result?.result?.value
const open = async url => {
  await send('Page.navigate', { url }, sessionId)
  for (let i = 0; i < 60; i++) {
    await new Promise(r => setTimeout(r, 250))
    const s = await js('JSON.stringify([document.readyState, location.href, document.body ? document.body.innerText : ""])')
    if (s) { const [st, href, text] = JSON.parse(s); if (st === 'complete' && href !== 'about:blank') return { href, text } }
  }
  return { href: '', text: '' }
}
// Which position (authuser=N) the account has. Asking by email silently answers for the first account, so look it up.
const done = async (code, text) => { await send('Target.closeTarget', { targetId }); (code ? console.error : console.log)(text); ws.close(); process.exit(code) }
await open('https://accounts.google.com/ListAccounts?gpsia=1&source=ogb&mo=1&origin=https://accounts.google.com')
const html = await js('document.documentElement.innerHTML') || ''
const raw = html.replace(/\\x([0-9a-f]{2})/gi, (_, h) => String.fromCharCode(parseInt(h, 16)))
const emails = [...raw.matchAll(/"gaia\.l\.a"[^\]]*?"([^"\s]+@[^"\s]+)"[^\]]*?\]/g)].map(m => m[1].toLowerCase())
if (process.argv.includes('--probe')) await done(0, JSON.stringify({ n: emails.length, order: emails.map(e => e.slice(0, 4)), len: raw.length }))
const n = emails.indexOf(EMAIL)
if (n < 0) await done(1, 'account not signed in on the PC')
const page = await open(`https://colab.research.google.com/tun/m/ccu-info?authuser=${n}`)
let v; try { v = JSON.parse(page.text.replace(/^\)\]\}'\s*/, '')) } catch {}
if (!page.href.startsWith('https://colab.research.google.com/') || !Array.isArray(v) || typeof v[0] !== 'number') await done(1, 'no balance in the answer')
await done(0, JSON.stringify({ balance: v[0], rate: v[1] || 0, active: v[2] || 0 }))
