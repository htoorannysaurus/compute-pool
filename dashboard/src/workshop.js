// The workshop: every worker is a real job from the live data. Built into assets/workshop.js by build.sh.
import * as T from 'three'
import { RoundedBoxGeometry } from 'three/addons/geometries/RoundedBoxGeometry.js'
import { mergeGeometries } from 'three/addons/utils/BufferGeometryUtils.js'
import { RoomEnvironment } from 'three/addons/environments/RoomEnvironment.js'

const VW = 9.75, TALL = 1.975, PITCH = .17, AIM = 7.24         // the view: world units across, height for each unit of width
const X = 4.45, BACK = -2.3, FRONT = 1.5, BAND = 1
const rooms = { gpu: [7.95, 5.25], cpu: [3.35, 3.6], hall: [-1.15, 3.5] }          // floor height, room height
const wall = { gpu: '#6d3f2e', cpu: '#2f4a52', hall: '#4a4438' }, top = rooms.gpu[0] + rooms.gpu[1]
const COLORS = ['#e4572e', '#2e86ab', '#f2b134', '#4caf7d', '#7a6ff0', '#e07a9b', '#3bb3b8', '#a3b84b', '#d98e4a', '#b8506b']

const f2 = n => n.toLocaleString('en-CA', { minimumFractionDigits: 2, maximumFractionDigits: 2 })
const clock = s => { s = Math.max(0, Math.floor(s)); const h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60, x = String(s % 60).padStart(2, '0'); return h ? `${h}:${String(m).padStart(2, '0')}:${x}` : `${m}:${x}` }
const ago = s => s < 60 ? 'just now' : s < 3600 ? `${Math.round(s / 60)} min ago` : s < 86400 ? `${Math.round(s / 3600)} h ago` : `${Math.round(s / 86400)} d ago`
const hash = s => { let h = 7; for (const c of s) h = (h * 31 + c.charCodeAt(0)) >>> 0; return h }
const named = new Map(), color = n => { if (!named.has(n)) named.set(n, COLORS[named.size % COLORS.length]); return named.get(n) }

// shapes and materials are shared, so a new worker costs almost nothing
const kept = new Map(), once = (k, f) => { if (!kept.has(k)) kept.set(k, f()); return kept.get(k) }
const M = (c, o = {}) => once('m' + (c.isColor ? c.getHexString() : c) + JSON.stringify(o), () => new T.MeshStandardMaterial({ color: c, roughness: .75, metalness: 0, ...o }))
const glow = (c, k = 2) => once('g' + c + k, () => new T.MeshStandardMaterial({ color: '#000', emissive: c, emissiveIntensity: k }))
const add = (p, g, m, x = 0, y = 0, z = 0, sh = true) => { const o = new T.Mesh(g, m); o.position.set(x, y, z); o.castShadow = o.receiveShadow = sh; p.add(o); return o }
const box = (w, h, d, r = .06) => once(`b${w},${h},${d},${r}`, () => new RoundedBoxGeometry(w, h, d, 2, Math.min(r, w / 2.01, h / 2.01, d / 2.01)))
const cyl = (a, b, h, n = 24) => once(`c${a},${b},${h},${n}`, () => new T.CylinderGeometry(a, b, h, n)), ball = r => once('s' + r, () => new T.SphereGeometry(r, r > .1 ? 24 : 10, r > .1 ? 16 : 8)), pill = (r, l) => once(`p${r},${l}`, () => new T.CapsuleGeometry(r, l, 6, 14))
// Join the parts of each group that share a material and never move apart: far fewer things to draw.
function fuse(root, loose = []) {
  const groups = []; root.traverse(o => { if (!o.isMesh) groups.push(o) })
  for (const g of groups) {
    const by = new Map(); for (const o of g.children) if (o.isMesh && !loose.includes(o) && o.renderOrder === 0) { const k = o.material.uuid + o.castShadow; by.set(k, [...(by.get(k) || []), o]) }
    for (const l of by.values()) { if (l.length < 2) continue
      const geo = mergeGeometries(l.map(o => { o.updateMatrix(); const q = o.geometry.index ? o.geometry.toNonIndexed() : o.geometry.clone(); return q.applyMatrix4(o.matrix) })), m = new T.Mesh(geo, l[0].material)
      m.castShadow = m.receiveShadow = l[0].castShadow; m.userData.own = true; g.remove(...l); g.add(m) }
  }
}
const dark = M('#1c222d'), shell = M('#d9cdb8', { roughness: .9 }), e_ = () => new T.Group()

const SKIN = ['#f0c8a0', '#c98d62', '#8d5a3b', '#e3b088', '#a86f48']
function person(name, pose, turn, since) {
  const col = color(name), i = hash(name + Math.round(since * 10)), move = {}, g = new T.Group(), b = new T.Group(); g.add(b); b.rotation.y = turn
  const cloth = M(col, { roughness: .85 }), skin = M(SKIN[i % 5], { roughness: .6 }), boot = M('#2a2320'), shirt = M('#efe6d6'), strap = M(new T.Color(col).multiplyScalar(.72))
  const sit = pose === 'rest', walk = pose === 'done', hip = sit ? .42 : .5
  for (const s of [-1, 1]) {
    const l = new T.Group(); l.position.set(s * .15, hip, 0); b.add(l); (move.legs ||= []).push(l)
    if (sit) l.rotation.x = -1.35; if (walk) l.rotation.x = s * .12
    add(l, pill(.115, .28), cloth, 0, -.2, 0); const f = add(l, box(.2, .15, .32, .07), boot, 0, -.43, .06); if (sit) f.rotation.x = 1.35
  }
  add(b, pill(.27, .3), cloth, 0, hip + .32, 0); add(b, pill(.262, .1), shirt, 0, hip + .54, 0)
  for (const s of [-1, 1]) { const p = add(b, box(.07, .36, .05, .02), strap, s * .13, hip + .52, .245); p.rotation.x = -.18 }
  add(b, box(.2, .15, .04, .02), strap, 0, hip + .3, .27)
  const head = new T.Group(); head.position.set(0, hip + 1.02, .02); b.add(head); move.head = head
  add(head, ball(.255), skin); for (const s of [-1, 1]) { add(head, ball(.034), M('#1a1512', { roughness: .2 }), s * .095, .0, .24); }
  add(head, ball(.045), skin, 0, -.05, .26)
  const hatC = M(new T.Color('#ffc531'), { roughness: .35 })
  const dome = add(head, new T.SphereGeometry(.295, 28, 14, 0, 7, 0, Math.PI / 2), hatC, 0, .07, -.01); dome.scale.y = .95
  add(head, cyl(.31, .33, .05), hatC, 0, .08, 0); const peak = add(head, cyl(.2, .22, .04), hatC, 0, .08, .2); peak.scale.x = 1.1; add(head, box(.09, .1, .5, .04), M('#ffb000', { roughness: .35 }), 0, .33, 0)
  // arm: shoulder angle, elbow angle
  const arm = (s, up, bend, out = .12) => { const a = new T.Group(); a.position.set(s * .29, hip + .62, 0); a.rotation.set(-up, 0, s * out); b.add(a); (move.arms ||= {})[s] = [a, e_(), up, bend]; add(a, pill(.085, .2), shirt, 0, -.15, 0)
    const e = move.arms[s][1]; e.position.y = -.32; e.rotation.x = -bend; a.add(e); add(e, pill(.075, .17), skin, 0, -.12, 0); const h = new T.Group(); h.position.y = -.3; e.add(h); add(h, ball(.095), M('#d8b48a')); return h }
  const steel = M('#c5ccd6', { metalness: .85, roughness: .28 }), wood = M('#a8703c')
  if (pose === 'pictures') {
    arm(1, 1.15, .35); arm(-1, 1.15, .35)
    const c = new T.Group(); c.position.set(0, 0, .92); b.add(c); for (let k = 0; k < 3; k++) { const q = add(c, cyl(.025, .03, 1.02, 8), dark, Math.sin(k * 2.1) * .2, .5, Math.cos(k * 2.1) * .2); q.rotation.set(-Math.cos(k * 2.1) * .38, 0, Math.sin(k * 2.1) * .38) }
    add(c, box(.42, .3, .36, .05), M('#20242c', { roughness: .4 }), 0, 1.12, 0); const n = add(c, cyl(.12, .14, .2), M('#3c434f', { metalness: .6, roughness: .3 }), 0, 1.12, .25); n.rotation.x = Math.PI / 2
    const gl = add(c, cyl(.09, .09, .03), glow('#8fd0ff', 1.6), 0, 1.12, .36, false); gl.rotation.x = Math.PI / 2; add(c, box(.16, .1, .12, .03), M('#20242c'), 0, 1.3, 0); add(c, ball(.035), glow('#ff4a3d', 5), .15, 1.3, -.05, false); move.flash = add(c, ball(.17), glow('#ffffff', 9), 0, 1.12, .42, false); move.flash.visible = false
  } else if (pose === 'check') {
    const h = arm(-1, .75, 1.0), k = arm(1, .95, 1.1, -.12); const cb = add(h, box(.42, .54, .04, .02), M('#b98046'), .12, .06, .08); cb.rotation.x = 1.0
    const pg = add(h, box(.35, .44, .02, .01), M('#fffaf0', { emissive: '#fffaf0', emissiveIntensity: .25 }), .12, .08, .11); pg.rotation.x = 1.0
    add(k, cyl(.018, .018, .3, 8), M('#e4572e'), 0, 0, .08).rotation.x = .7
    const t = new T.Group(); t.position.set(0, 0, 1.05); b.add(t); add(t, box(.12, .8, .12, .03), dark, 0, .4, 0); const sc = add(t, box(.78, .56, .09, .04), M('#20242c', { roughness: .4 }), 0, 1.05, 0); const lit = add(t, box(.68, .46, .03, .02), glow('#7fd6a4', 1.1), 0, 1.05, -.05, false); add(t, box(.4, .05, .4, .02), dark, 0, .03, 0)
  } else if (pose === 'script' || pose === 'job') {
    arm(-1, .8, .55); const h = arm(1, 2.15, .55, .05); const ham = new T.Group(); h.add(ham); ham.rotation.x = -1.1; add(ham, cyl(.03, .035, .6, 10), wood, 0, .2, 0); add(ham, box(.17, .17, .36, .04), steel, 0, .5, 0)
    const t = new T.Group(); t.position.set(0, 0, .82); b.add(t); add(t, box(.5, .5, .42, .06), M('#6b4a30'), 0, .25, 0); add(t, box(.62, .16, .34, .05), M('#596372', { metalness: .8, roughness: .35 }), 0, .6, 0); add(t, box(.3, .09, .2, .03), glow('#ff7a1c', 4), 0, .72, 0, false)
    for (const [x, y, z] of [[.2, .98, .1], [-.18, 1.05, .05], [.05, 1.16, -.1], [.3, .85, -.05]]) (move.sparks ||= []).push([add(t, ball(.026), glow('#ffd27a', 6), x, y, z, false), x, y, z])
  } else if (pose === 'wait') { arm(1, .1, .15); const h = arm(-1, .15, 1.75); add(h, box(.2, .28, .02, .01), M('#fff6dc', { emissive: '#fff6dc', emissiveIntensity: .3 }), 0, -.02, .12).rotation.x = 1.4; head.rotation.set(.12, -.25, 0) }
  else if (pose === 'done') { arm(1, .85, .75, -.05); arm(-1, .85, .75, -.05); add(b, box(.56, .4, .4, .04), M('#c48a4c'), 0, hip + .42, .55); add(b, box(.1, .41, .41, .02), M('#ecd9a8'), 0, hip + .42, .55) }
  else if (pose === 'rest') { arm(1, .75, 1.35, -.1); const h = arm(-1, .5, .7); const c = new T.Group(); c.position.set(.2, hip + .55, .42); b.add(c); move.cup = c; add(c, cyl(.09, .08, .16), M('#f3efe6')); head.rotation.x = .1 }
  const own = g.userData; own.body = b; own.move = move; own.pose = pose; own.turn = turn; own.phase = (i % 97) / 9.7; fuse(g, [move.flash, ...(move.sparks || []).map(q => q[0])]); return g
}


/* How each worker moves. t: seconds, walking: still on the way to its place. */
function act(p, t, walking) {
  const { move: m, pose, phase, body } = p.userData, k = t + phase, legs = m.legs
  if (pose !== 'rest') { const s = walking ? Math.sin(t * 10) * .6 : pose === 'done' ? .12 : 0; legs[0].rotation.x = -s; legs[1].rotation.x = s; body.position.y = walking ? Math.abs(Math.sin(t * 10)) * .05 : Math.sin(k * 1.9) * .012 }
  if (pose === 'pictures') { const c = k % 3.2; m.flash.visible = c < .09 || (c > .2 && c < .27); m.head.rotation.set(.1 + Math.sin(k * .9) * .06, Math.sin(k * .7) * .12, 0) }
  else if (pose === 'check') { const c = k % 4, up = c > 2.6; m.head.rotation.x += ((up ? -.02 : .34) - m.head.rotation.x) * .15; m.arms[1][1].rotation.x = -1.1 + (up ? 0 : Math.sin(k * 13) * .1); m.arms[1][0].rotation.z = -.12 + (up ? 0 : Math.sin(k * 6) * .1) }
  else if (pose === 'script' || pose === 'job') {
    const c = (k % 1.05) / 1.05, lift = c < .62 ? 1 - Math.pow(1 - c / .62, 2) : c < .74 ? 1 - Math.pow((c - .62) / .12, 2) : 0      // up slowly, down hard
    m.arms[1][0].rotation.x = -(1.0 + lift * 1.25); m.arms[1][1].rotation.x = -(.35 + lift * .3); m.head.rotation.x = .24 - lift * .1
    const f = (c - .74) / .26; for (const [o, x, y, z] of m.sparks) { o.visible = f >= 0 && f < .85; if (o.visible) o.position.set(x * (.3 + f * 1.9), .74 + (y - .62) * f * 2.1 - f * f * .75, z + f * .12) }
  } else if (pose === 'wait') { m.head.rotation.set(.1, Math.sin(k * .55) * .5, 0); const s = Math.sin(k * 5); if (!walking && k % 7 > 4.6) legs[1].rotation.x = -Math.max(0, s) * .18; body.rotation.z = Math.sin(k * .8) * .02 }
  else if (pose === 'done') m.head.rotation.set(0, Math.sin(k * .6) * .16, 0)
  else if (pose === 'rest') { const c = k % 6, sip = c < 1.8 ? Math.sin(c / 1.8 * Math.PI) : 0; m.arms[1][0].rotation.x = -.75 - sip * .22; m.arms[1][1].rotation.x = -1.35 - sip * .5; m.cup.position.set(.2 - sip * .1, .97 + sip * .3, .42 - sip * .03); m.head.rotation.x = .12 - sip * .14; legs[0].rotation.x = -1.35 + Math.sin(k * 1.6) * .12; legs[1].rotation.x = -1.35 - Math.sin(k * 1.6) * .12 }
}

export async function create(host) {
  await Promise.race([Promise.all(['800 40px Archivo', '600 13px Archivo'].map(f => document.fonts.load(f))), new Promise(r => setTimeout(r, 2500))])
  const canvas = document.createElement('canvas'), R = new T.WebGLRenderer({ canvas, antialias: true, alpha: true, powerPreference: 'low-power' })
  canvas.setAttribute('role', 'img'); host.replaceChildren(canvas)
  R.shadowMap.enabled = true; R.shadowMap.type = T.PCFShadowMap; R.shadowMap.autoUpdate = false; R.toneMapping = T.ACESFilmicToneMapping; R.toneMappingExposure = 1.05
  const S = new T.Scene(), pm = new T.PMREMGenerator(R); S.environment = pm.fromScene(new RoomEnvironment(), .04).texture; S.environmentIntensity = .13; pm.dispose()
  const fans = [], lights = { gpu: [], cpu: [], hall: [] }, glows = { gpu: [], cpu: [] }
  // something that shines only while its machine is on
  const lit = (room, on, k, off, j) => { const m = new T.MeshStandardMaterial({ color: '#000' }); glows[room].push(v => { m.emissive.set(v ? on : off); m.emissiveIntensity = v ? k : j }); return m }

  for (const [k, [y, h]] of Object.entries(rooms)) {
  add(S, new T.BoxGeometry(2 * X, h, .2), M(wall[k], { roughness: .95 }), 0, y + h / 2, BACK)
  add(S, new T.BoxGeometry(.2, h, FRONT - BACK), M(wall[k], { roughness: .95 }), -X + .1, y + h / 2, (FRONT + BACK) / 2)
  add(S, new T.BoxGeometry(.2, h, FRONT - BACK), M(wall[k], { roughness: .95 }), X - .1, y + h / 2, (FRONT + BACK) / 2)
  add(S, new T.BoxGeometry(2 * X, .12, FRONT - BACK), M('#8a6a4a', { roughness: .8 }), 0, y - .06, (FRONT + BACK) / 2)
  add(S, new T.BoxGeometry(2 * X + .3, BAND - .1, FRONT - BACK), M('#232a37', { roughness: .85 }), 0, y - .12 - (BAND - .1) / 2, (FRONT + BACK) / 2 + .12)
  add(S, new T.BoxGeometry(.24, h, .24), shell, -X, y + h / 2, FRONT); add(S, new T.BoxGeometry(.24, h, .24), shell, X, y + h / 2, FRONT)
  for (let i = 0; i < 9; i++) add(S, new T.BoxGeometry(.03, h, .03), M('#000', { transparent: true, opacity: .18 }), -4 + i, y + h / 2, BACK + .11, false)
}
const top = rooms.gpu[0] + rooms.gpu[1]
add(S, new T.BoxGeometry(2 * X + .5, .72, FRONT - BACK + .5), M('#e8dcc4', { roughness: .8 }), 0, top + .13, (FRONT + BACK) / 2)


  for (const [room, xs, z, c, power] of [['gpu', [1.3, 3.3], .5, '#ffc27a', 22], ['cpu', [1.3, 3.3], .5, '#ffd9a0', 20], ['hall', [-1.2, 3.6], .3, '#ffcf96', 16]]) {
    const y = rooms[room][0] + rooms[room][1], bulb = room === 'hall' ? glow(c, 7) : lit(room, c, 7, '#4a4238', .4)
    for (const x of xs) { add(S, cyl(.015, .015, .5), dark, x, y - .25, z); add(S, cyl(.1, .32, .24), M('#e9e2d2', { side: T.DoubleSide, roughness: .4 }), x, y - .58, z); add(S, ball(.11), bulb, x, y - .66, z, false) }
    const l = new T.PointLight(c, power, 10, 1.6); l.position.set((xs[0] + xs[1]) / 2, y - .85, z); S.add(l); lights[room].push([l, power, power * .1])
    const s = new T.SpotLight('#ffe2b8', 150, 30, .62, .7, 1.7); s.position.set(-4.5, y + 1.2, 8); s.target.position.set(.4, rooms[room][0] + .8, -.4); s.castShadow = true
    s.shadow.mapSize.set(1024, 1024); s.shadow.radius = 4; s.shadow.bias = -.0008; s.shadow.normalBias = .03; s.shadow.camera.near = 2; s.shadow.camera.far = 22; S.add(s, s.target); lights[room].push([s, 150, 40])
  }
  const key = new T.DirectionalLight('#cfdcff', .6); key.position.set(-5, 17, 13); key.target.position.set(0, 4, 0); S.add(key, key.target)
  const heat = new T.PointLight('#ff7a22', 9, 9, 1.4); heat.position.set(0, rooms.gpu[0] + 1.3, 1.1); S.add(heat); lights.gpu.push([heat, 9, 0])

  function card(y) {
  const g = new T.Group(); g.position.set(0, y + 2.66, BACK + .55); S.add(g)
  const body = M('#262a33', { metalness: .6, roughness: .38 })
  add(g, box(7.9, 1.95, .7, .16), body); add(g, box(7.5, .13, .74, .05), lit('gpu', '#ff8a2a', 3.2, '#3a2a1c', .5), 0, .84, .02, false)
  add(g, box(3.4, .22, .1), M('#d9a441', { metalness: .9, roughness: .3 }), -.9, -1.07, 0)
  for (let i = 0; i < 2; i++) { const p = add(g, cyl(.055, .055, 7.2), M('#c77a43', { metalness: .9, roughness: .3 }), 0, -.76 + i * .09, .3); p.rotation.z = Math.PI / 2 }
  for (const x of [-2.55, 0, 2.55]) {
    add(g, new T.TorusGeometry(.84, .075, 12, 48), M('#59606e', { metalness: .8, roughness: .3 }), x, 0, .37)
    const b = add(g, cyl(.8, .8, .06, 48), lit('gpu', '#7a2c08', .9, '#14161c', .3), x, 0, .33, false); b.rotation.x = Math.PI / 2
    const fan = new T.Group(); fan.position.set(x, 0, .42); fan.rotation.z = x; g.add(fan); fans.push(fan)
    for (let i = 0; i < 9; i++) { const s = new T.Group(); s.rotation.z = i * Math.PI * 2 / 9; fan.add(s); const q = add(s, box(.2, .58, .035, .015), M('#aeb6c4', { metalness: .5, roughness: .35 }), .05, .46, 0); q.rotation.set(0, .55, -.28) }
    const hub = add(fan, cyl(.2, .2, .14), M('#15181f', { roughness: .4 }), 0, 0, .02); hub.rotation.x = Math.PI / 2
  }
}
  card(rooms.gpu[0])
  function cabinet(y) {
  const g = new T.Group(); g.position.set(0, y, BACK + .65); S.add(g)
  add(g, box(2.1, 1.75, .9, .1), M('#6f8790', { metalness: .35, roughness: .5 }), 0, .92, 0); add(g, box(2.25, .14, 1, .05), M('#46585f'), 0, 1.84, 0)
  add(g, box(.82, .82, .1, .04), M('#1b2226'), -.38, 1.08, .46); add(g, box(.42, .42, .08, .03), M('#c9d3d6', { metalness: .9, roughness: .25 }), -.38, 1.08, .52)
  for (let i = 0; i < 6; i++) for (const s of [-1, 1]) { add(g, box(.05, .1, .04, .01), M('#d9b25a', { metalness: .9, roughness: .3 }), -.38 - .3 + i * .12, 1.08 + s * .45, .48); add(g, box(.1, .05, .04, .01), M('#d9b25a', { metalness: .9, roughness: .3 }), -.38 + s * .45, 1.08 - .3 + i * .12, .48) }
  for (let i = 0; i < 3; i++) add(g, ball(.055), lit('cpu', ['#6fe08a', '#6fe08a', '#ffd166'][i], 3, '#2b3a30', .4), .42 + i * .2, 1.38, .47, false)
  for (let i = 0; i < 4; i++) add(g, box(.56, .05, .04, .02), M('#3b4a50'), .62, 1.1 - i * .15, .46)
  add(g, cyl(.13, .13, 1), M('#6f8790', { metalness: .35, roughness: .5 }), .6, 2.3, 0)
}
  cabinet(rooms.cpu[0])
  const hall = rooms.hall[0], bench = new T.Group(); S.add(bench)
  add(bench, box(8, .14, .55), M('#a8703c'), 0, hall + .42, .3); for (const x of [-3.6, 0, 3.6]) add(bench, box(.14, .4, .5), dark, x, hall + .2, .3)

  /* the roof sign: the number */
  const sc = document.createElement('canvas'); sc.width = 1600; sc.height = 470; const st = new T.CanvasTexture(sc); st.colorSpace = T.SRGBColorSpace; st.anisotropy = 8
  { const sw = 8.7, sh = sw * 470 / 1600, y = top + .8 + sh / 2, rod = M('#3a4250', { metalness: .6, roughness: .5 })
    for (const px of [-3.4, -1.15, 1.15, 3.4]) { add(S, cyl(.05, .05, sh + .2, 8), rod, px, y - .25, -.45); add(S, cyl(.035, .035, sh, 8), rod, px + .25, y - .4, -.8).rotation.x = .35 }
    add(S, box(sw + .2, sh + .1, .12, .1), M('#171c27', { roughness: .6 }), 0, y, -.35)
    add(S, new T.PlaneGeometry(sw, sh), new T.MeshBasicMaterial({ map: st, transparent: true, toneMapped: false }), 0, y, -.27, false).renderOrder = 2
    const l = new T.PointLight('#ffb45a', 8, 7, 1.5); l.position.set(0, y - .4, 1.6); S.add(l) }
  let said = ''
  function sign(D) {
    const n = D.used == null ? '\u2013' : f2(D.used), second = D.mode === 'unknown' ? "can't tell right now" : D.rate ? `${f2(D.rate)} an hour now` : 'nothing running'
    if (said === n + second) return; said = n + second
    const x = sc.getContext('2d'); x.clearRect(0, 0, 1600, 470); x.textBaseline = 'alphabetic'; x.shadowColor = '#ff8a1e'; x.shadowBlur = 34; x.fillStyle = '#ffd489'
    let size = 380; const fit = () => { x.font = `800 ${size}px Archivo`; x.letterSpacing = '-10px'; return x.measureText(n).width }; while (fit() > 900) size -= 10
    const w = x.measureText(n).width; x.fillText(n, 20, 235 + size * .355); x.letterSpacing = '0px'; x.shadowBlur = 18
    let small = 92; for (;;) { x.font = `700 ${small}px Archivo`; if (Math.max(x.measureText('units used today').width, x.measureText(second).width) < 1580 - w - 60 || small < 50) break; small -= 2 }
    x.fillText('units used today', w + 60, 190); x.shadowColor = D.rate ? '#ff8a1e' : 'transparent'; x.fillStyle = D.rate ? '#ff9a4a' : '#a9b8cd'; x.fillText(second, w + 60, 345); st.needsUpdate = true
  }

  fuse(S)

  /* the view, and labels tied to places in it */
  const cam = new T.OrthographicCamera(-VW / 2, VW / 2, VW * TALL / 2, -VW * TALL / 2, .1, 100); cam.position.set(0, AIM + Math.sin(PITCH) * 40, Math.cos(PITCH) * 40); cam.lookAt(0, AIM, 0); cam.updateMatrixWorld()
  const at = (x, y, z) => { const v = new T.Vector3(x, y, z).project(cam); return [(v.x + 1) * 50, (1 - v.y) * 50] }       // in percent
  const place = (e, x, y, z) => { const [l, t] = at(x, y, z); e.style.left = l + '%'; e.style.top = t + '%' }
  const el = (cls, ...kids) => { const e = document.createElement('div'); e.className = cls; e.append(...kids); host.append(e); return e }, tagOf = (t, s) => { const e = document.createElement(t); e.textContent = s || ''; return e }
  const heads = {}, title = (id, x, y, a, b = '') => { const h = heads[id] ||= el('room', tagOf('b'), tagOf('i')); h.children[0].textContent = a; h.children[1].textContent = b; h.hidden = !a; place(h, x, y, FRONT) }
  const plain = {}, note = (id, floor, t) => { const e = plain[id] ||= el('tag', tagOf('b')); e.firstChild.textContent = t; e.hidden = !t; place(e, 0, floor - .16, FRONT + .1) }
  const who = el('who'); place(who, 0, top + .13, FRONT + .1)

  /* the crew: people stay the same person from one update to the next */
  const crew = new Map(); let first = true, D = null
  function seat(list, room, pose, sub, x0, x1, z, turn, here) {
    const n = list.length; if (n > 4) x1 -= .25; const w = (x1 - x0) / Math.max(n, 1), tight = w < 1.7
    list.forEach((j, i) => {
      const ps = pose(j), id = `${room}|${ps}|${j.name}|${j.at || j.since}`, x = x0 + w * (i + .5); here.add(id); let c = crew.get(id)
      if (!c) { const p = person(j.name, ps, turn, j.at || j.since); c = { p, tag: el('tag', tagOf('b', j.name), tagOf('span')), from: null }; S.add(p); crew.set(id, c); c.fresh = !first && ps !== 'rest' }
      const off = ps === 'wait' || ps === 'done' || ps === 'rest' ? 0 : tight ? .22 : .4; c.home = x - off; c.sub = () => sub(j)
      if (c.fresh) { c.p.position.x = c.home - 1.6; c.fresh = false } else if (first || still.matches || c.x == null) c.p.position.x = c.home
      c.x = x; c.p.position.y = rooms[room][0]; c.p.position.z = z + (tight && i % 2 ? -.35 : 0); c.p.scale.setScalar(tight ? 1.066 : 1.24)
      place(c.tag, x, rooms[room][0] - .16, FRONT + .1); c.tag.style.maxWidth = `calc(${w / VW * 100}% - 4px)`; c.tag.classList.toggle('tight', tight)
    })
  }
  function update(next) {
    D = next; const now = D.now(), g = D.gpu, c = D.cpu, here = new Set(), idle = D.mode === 'idle', going = j => clock(D.now() - j.since)
    for (const [k, on] of [['gpu', !!g], ['cpu', !!c]]) { for (const [l, a, b] of lights[k]) l.intensity = on ? a : b; for (const f of glows[k]) f(on) }
    bench.visible = idle
    if (g) seat(g.running.slice(0, 6), 'gpu', j => j.what, going, -4.2, 4.2, .55, 1, here)
    if (c) seat(c.running.slice(0, 6), 'cpu', j => j.what, going, -4.2, 4.2, .65, 1, here)
    const extra = m => m && m.running.length > 6 ? `, ${m.running.length - 6} more jobs` : '', off = D.mode === 'unknown' ? 'not known' : 'off'
    title('gpu', -4.1, top - .42, D.gpuName || 'Graphics card', g ? (g.rate ? f2(g.rate) + ' an hour' : 'on') + extra(g) : off); title('cpu', -4.1, rooms.cpu[0] + rooms.cpu[1] - .16, 'Ordinary machine', c ? (c.rate ? f2(c.rate) + ' an hour' : 'on') + extra(c) : off)
    const empty = m => m && !m.running.length ? (m.known ? 'On, no job right now' : 'Started by another tool') : ''; note('gpu', rooms.gpu[0], empty(g)); note('cpu', rooms.cpu[0], empty(c))
    if (idle) { seat(D.done.slice(0, 4), 'hall', () => 'rest', j => ago(D.now() - j.at), -4.2, 4.2, .35, .25, here); title('wait', -4.1, hall + rooms.hall[1] - .16, D.done.length ? 'On a break' : ''); title('out', 0, hall, '') }
    else {
      const q = [...(g ? g.queue : []), ...(c ? c.queue : [])], shown = q.slice(0, q.length > 3 ? 3 : 4), mid = shown.length > 2 ? 1 : 0, out = D.done.filter(j => D.now() - j.at < 3600).slice(0, 2), y = hall + rooms.hall[1] - .16
      seat(shown, 'hall', () => 'wait', going, -4.2, mid - .1, .6, .5, here); seat(out, 'hall', () => 'done', j => j.units < .005 ? 'under 0.01' : `+${f2(j.units)}`, mid + .1, 4.2, .6, 1.15, here)
      title('wait', -4.1, y, D.mode === 'unknown' ? '' : q.length ? 'Waiting' : 'Nobody waiting', q.length > shown.length ? `${q.length - shown.length} more` : ''); title('out', mid + .2, y, out.length ? 'Just finished' : '')
    }
    for (const [id, m] of crew) if (!here.has(id)) { S.remove(m.p); m.p.traverse(o => { if (o.userData.own) o.geometry.dispose() }); m.tag.remove(); crew.delete(id) }
    const by = {}; let n = 0; for (const j of [...(g ? g.running : []), ...(c ? c.running : [])]) { by[j.project] = (by[j.project] || 0) + 1; n++ }
    const ps = Object.entries(by).sort((a, b) => b[1] - a[1])
    who.textContent = D.mode === 'unknown' ? "Can't see the machines right now" : idle ? 'Everyone is resting' : !n ? 'Machines on, no job' : ps.length === 1 ? `${n} ${n === 1 ? 'job' : 'jobs'} running for ${ps[0][0]}` : ps.slice(0, 2).map(p => `${p[1]} ${p[0]}`).join(', ') + (ps.length > 2 ? `, ${ps.slice(2).reduce((s, p) => s + p[1], 0)} other` : '')
    canvas.setAttribute('aria-label', `A workshop. ${who.textContent}.`); sign(D); times(); first = false; dirty = true; paint()
  }
  const times = () => { if (D) for (const c of crew.values()) { const t = c.sub(); if (c.tag.lastChild.textContent !== t) c.tag.lastChild.textContent = t } }

  /* drawing: 30 pictures a second, none while hidden or off screen, one per change with reduced motion */
  const still = matchMedia('(prefers-reduced-motion: reduce)'), api = { update, frames: 0 }; let dirty = true, raf = 0, last = 0, T0 = 0, seen = true, lost = false
  function draw(t) {
    raf = 0; if (lost || !D || document.hidden || !seen) { last = 0; return }
    if (!still.matches && last && t - last < 31) { raf = requestAnimationFrame(draw); return }
    const dt = still.matches || !last ? 0 : Math.min(.1, (t - last) / 1000); last = t; T0 += dt; const time = still.matches ? 1.33 : T0
    if (D.gpu) for (const f of fans) f.rotation.z -= dt * 7
    for (const c of crew.values()) { const gap = c.home - c.p.position.x, far = Math.abs(gap) > .02; if (far) c.p.position.x += still.matches ? gap : Math.sign(gap) * Math.min(Math.abs(gap), dt * 1.5); act(c.p, time, far && !still.matches) }
    if (still.matches || api.frames % 3 === 0 || dirty) { R.shadowMap.needsUpdate = true; dirty = false }
    R.info.autoReset = false; R.info.reset(); R.render(S, cam); api.frames++; if (!still.matches) raf = requestAnimationFrame(draw)
  }
  const paint = () => { if (!raf) raf = requestAnimationFrame(draw) }
  function size() { const w = host.clientWidth; if (!w) return; R.setPixelRatio(Math.min(2, devicePixelRatio || 1)); R.setSize(w, w * TALL, false); paint() }
  new ResizeObserver(size).observe(host); size()
  new IntersectionObserver(([e]) => { seen = e.isIntersecting; dirty = true; if (seen) paint() }).observe(host)
  document.addEventListener('visibilitychange', () => { if (!document.hidden) paint() }); still.addEventListener('change', paint)
  canvas.addEventListener('webglcontextlost', e => { e.preventDefault(); lost = true }); canvas.addEventListener('webglcontextrestored', () => { lost = false; paint() })
  setInterval(() => { if (!document.hidden && seen) times() }, 1000)
  api.calls = () => R.info.render.calls
  return api
}
