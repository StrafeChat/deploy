// Same-instance real API/gateway baseline. Synthetic accounts only. No durable
// publication/replay implementation or complete client E2EE certification.
import fs from 'node:fs'
import crypto from 'node:crypto'
import { execFileSync } from 'node:child_process'

if (process.env.REGIONAL_APP_DISPOSABLE !== '1') throw new Error('Disposable app fixture required')
const env = process.env
const work = env.REGIONAL_APP_WORK
const label = env.REGIONAL_APP_LABEL
if (!label?.startsWith('strafe-regional-app-')) throw new Error('Invalid fixture label')
const D = { api: env.REGIONAL_API_DALLAS, gw: env.REGIONAL_GATEWAY_DALLAS }
const G = { api: env.REGIONAL_API_GERMANY, gw: env.REGIONAL_GATEWAY_GERMANY }
const ids = Object.fromEntries(['DALLAS_DB','GERMANY_DB','DALLAS_API','GERMANY_API','DALLAS_GATEWAY','GERMANY_GATEWAY','DALLAS_REDIS','GERMANY_REDIS'].map(key => [key, env['REGIONAL_CONTAINER_' + key]]))
const redisKeys = pattern => [ids.DALLAS_REDIS, ids.GERMANY_REDIS].map(r => docker('exec', r, 'redis-cli', 'KEYS', pattern).trim()).join('')
function docker(...args) { return execFileSync('docker', args, { encoding: 'utf8', timeout: 90000 }).trim() }
for (const id of Object.values(ids)) {
  if (!/^[a-f0-9]{64}$/.test(id)) throw new Error('Full immutable container ID required')
  if (docker('inspect','--format','{{index .Config.Labels "strafe.regional-app"}}',id) !== label) throw new Error('Container outside owned fixture')
}
const parse = text => JSON.parse(text.replace(/([:\[,]\s*)(-?\d{16,})(?=\s*[,\]}])/g, '$1"$2"'))
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms))
function totpCode(secret, stepOffset = 0) {
  const alpha = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'
  const clean = secret.replace(/=+$/,'').toUpperCase().replace(/[^A-Z2-7]/g,'')
  let bits = 0, val = 0
  const bytes = []
  for (const ch of clean) {
    val = (val << 5) | alpha.indexOf(ch)
    bits += 5
    if (bits >= 8) { bytes.push((val >>> (bits - 8)) & 0xff); bits -= 8 }
  }
  const step = Math.floor(Date.now() / 30000) + stepOffset
  const msg = Buffer.alloc(8)
  msg.writeBigUInt64BE(BigInt(step))
  const h = crypto.createHmac('sha1', Buffer.from(bytes)).update(msg).digest()
  const off = h[h.length - 1] & 0x0f
  const num = ((h[off] & 0x7f) << 24) | ((h[off+1] & 0xff) << 16) | ((h[off+2] & 0xff) << 8) | (h[off+3] & 0xff)
  return String(num % 1000000).padStart(6, '0')
}
const checks = []
function check(condition, name) {
  if (!condition) throw new Error(name)
  checks.push(name); console.log('PASS ' + name)
}
async function req(region, token, method, path, body) {
  const res = await fetch(region.api + path, { method, signal: AbortSignal.timeout(15000), headers: { 'Content-Type':'application/json', ...(token ? { Authorization: 'Bearer ' + token } : {}) }, body: body === undefined ? undefined : JSON.stringify(body) })
  const text = await res.text()
  let data
  try { data = parse(text) } catch { data = null }
  return { status: res.status, data }
}
async function must(region, token, method, path, body) {
  const r = await req(region,token,method,path,body)
  if (r.status >= 300) throw new Error(`${method} ${path} returned ${r.status}`)
  return r.data
}
async function eventually(fn, label, ms=30000) {
  const until = Date.now()+ms
  while (Date.now()<until) {
    if (await fn()) return
    await sleep(150)
  }
  throw new Error('Timed out: ' + label)
}
async function account(region, username) {
  const body = { email:username+'@example.com', username, password:'Regional-fixture-Password1!', date_of_birth:'2000-01-01T00:00:00Z' }
  await must(region,null,'POST','/auth/register',body)
  const auth = await must(region,null,'POST','/auth/login',{email:body.email,password:body.password})
  if (!auth.token) throw new Error('No fixture session')
  const me = await must(region,auth.token,'GET','/users/@me')
  return { id:String(me.id), token:auth.token }
}
const sockets=[]
async function connect(region,user,space) {
  const ws = new WebSocket(region.gw+'?token='+encodeURIComponent(user.token))
  const g = { ws, events:[], closed:false }
  sockets.push(g)
  g.ready = await new Promise((resolve,reject) => {
    let settled = false
    const timeout = setTimeout(()=>{settled=true;reject(new Error('Gateway READY timeout'))},20000)
    ws.onmessage = event => {
      const p = parse(String(event.data))
      if (p.op===4) { settled=true; clearTimeout(timeout); resolve(p.d) }
      if (p.op===3) g.events.push({type:p.d?.t||p.d?.type, data:p.d?.d??p.d?.data??p.d})
    }
    ws.onerror = () => { if (!settled) { settled=true; clearTimeout(timeout); reject(new Error('Fixture gateway error')) } }
    ws.onclose = () => { g.closed=true; clearInterval(g.heartbeat); if (!settled) { settled=true; clearTimeout(timeout); reject(new Error('Fixture gateway closed')) } }
  })
  g.heartbeat=setInterval(()=>{if (!g.closed) ws.send(JSON.stringify({op:0}))},10000)
  g.subscribe = id => ws.send(JSON.stringify({op:1,d:{space_id:String(id)}}))
  if (space) {
    g.subscribe(space)
    for (const room of g.ready.space_rooms?.[space]||[]) g.subscribe(room.id)
  }
  await sleep(300)
  return g
}
const saw = (g,type,id) => g.events.some(e=>e.type===type && String(e.data?.id)===String(id))
async function history(region,user,room) {
  const body=await must(region,user.token,'GET',`/rooms/${room}/messages?limit=100`)
  const rows=Array.isArray(body)?body:body?.messages
  if (!Array.isArray(rows)) throw new Error('Unexpected message history shape')
  return rows
}
let lastSend=0
async function send(region,user,room,body) {
  await sleep(Math.max(0,800-(Date.now()-lastSend)));lastSend=Date.now()
  return must(region,user.token,'POST',`/rooms/${room}/messages`,body)
}
async function ready(region) {
  const http=region.gw.replace('ws://','http://').replace('/events','/readyz')
  await eventually(async()=>{try{return (await fetch(http,{signal:AbortSignal.timeout(2000)})).status===204}catch{return false}},'gateway recovery',60000)
}
let outcome
try {
  const identityD=await must(D,null,'GET','/.well-known/strafe')
  const identityG=await must(G,null,'GET','/.well-known/strafe')
  check(identityD.domain==='regional.test'&&identityG.domain===identityD.domain&&identityD.public_key&&identityD.public_key===identityG.public_key,'both regional APIs advertise the same instance domain and signing identity')
  const alice=await account(D,'regional_alice')
  const bob=await account(G,'regional_bob')
  check(String((await must(G,alice.token,'GET','/users/@me')).id)===alice.id,'same account/session accepted through both regional APIs')
  const space=await must(D,alice.token,'POST','/spaces',{name:'Regional app fixture'})
  const sp=String(space.id)
  const room=await must(D,alice.token,'POST',`/spaces/${sp}/rooms`,{name:'open',type:3})
  const privateRoom=await must(D,alice.token,'POST',`/spaces/${sp}/rooms`,{name:'revoked-later',type:3})
  const encrypted=await must(D,alice.token,'POST',`/spaces/${sp}/rooms`,{name:'encrypted',type:3,e2ee_enabled:true})
  const invite=await must(D,alice.token,'POST',`/spaces/${sp}/invites`,{})
  const joined=await must(G,bob.token,'POST',`/spaces/invites/${invite.code}/join`)
  check(String(joined.id||joined.space?.id)===sp,'both APIs serve one Space id, not federated mirrors')
  const pm=await must(D,alice.token,'POST','/rooms',{recipient_id:bob.id})
  check(pm.e2ee_enabled===true,'PM encryption remains enabled by default')
  let gd=await connect(D,alice,sp)
  let gg=await connect(G,bob,sp)
  const original=await send(D,alice,room.id,{plaintext:'before edit'})
  const removed=await send(G,alice,room.id,{plaintext:'deleted while offline'})
  await eventually(()=>saw(gg,'MESSAGE_CREATE',original.id),'cross-region MESSAGE_CREATE')
  await eventually(()=>saw(gd,'MESSAGE_CREATE',removed.id),'reverse-region MESSAGE_CREATE')
  check(true,'real message writes reach both regional gateways')
  const secret=await send(D,alice,privateRoom.id,{plaintext:'visible before revocation'})
  await eventually(()=>saw(gg,'MESSAGE_CREATE',secret.id),'initial private-room membership')
  const cipher='OPAQUE-CIPHERTEXT-FIXTURE'
  const encryptedMessage=await send(G,alice,encrypted.id,{ciphertext:cipher,plaintext:'MUST-NOT-BE-STORED',sender_device_id:'1'})
  const encryptedHistory=await history(D,bob,encrypted.id)
  check(encryptedHistory.some(m=>String(m.id)===String(encryptedMessage.id)&&m.ciphertext===cipher)&&!JSON.stringify(encryptedHistory).includes('MUST-NOT-BE-STORED'),'encrypted room preserves opaque ciphertext and drops supplied plaintext')

  const killed=Number(docker('exec',ids.DALLAS_REDIS,'redis-cli','CLIENT','KILL','TYPE','PUBSUB'))+Number(docker('exec',ids.GERMANY_REDIS,'redis-cli','CLIENT','KILL','TYPE','PUBSUB'))
  check(killed>=2,'actual Redis Pub/Sub sockets interrupted')
  await eventually(()=>gd.closed&&gg.closed,'gateway admission fence closes old sockets')
  check(true,'both old sockets close after their event transport gap')
  // No connected observer during these mutations. Catch-up uses current history,
  // never blindly replays the original create event of an edited/deleted message.
  const missed=await send(D,alice,room.id,{plaintext:'created while observers offline'})
  await must(G,alice.token,'PATCH',`/rooms/${room.id}/messages/${original.id}`,{plaintext:'current edited content'})
  await must(D,alice.token,'DELETE',`/rooms/${room.id}/messages/${removed.id}`)
  const everyone=String(space.everyone_role_id||(await must(D,alice.token,'GET',`/spaces/${sp}`)).everyone_role_id)
  await must(D,alice.token,'PUT',`/spaces/${sp}/rooms/${privateRoom.id}/overrides/${everyone}`,{allow:'0',deny:'1'})
  await send(D,alice,privateRoom.id,{plaintext:'must remain private after gap'})
  await ready(D);await ready(G)
  gd=await connect(D,alice,sp);gg=await connect(G,bob,sp)
  const current=await history(G,bob,room.id)
  check(current.some(m=>String(m.id)===String(missed.id)),'reconnect history contains acknowledged offline create')
  check(current.some(m=>String(m.id)===String(original.id)&&m.plaintext==='current edited content'),'reconnect history contains current edit')
  check(!current.some(m=>String(m.id)===String(removed.id)),'reconnect history excludes offline deletion')
  check(!(gg.ready.space_rooms?.[sp]||[]).some(r=>String(r.id)===String(privateRoom.id)),'fresh READY omits room revoked during the gap')
  check((await req(G,bob.token,'GET',`/rooms/${privateRoom.id}/messages`)).status===403,'revoked member cannot fetch private history')
  gg.subscribe(privateRoom.id)
  const hidden=await send(D,alice,privateRoom.id,{plaintext:'not for revoked member'})
  const visible=await send(D,alice,room.id,{plaintext:'authorized liveness probe'})
  await eventually(()=>saw(gg,'MESSAGE_CREATE',visible.id),'authorized stream after reconnect')
  await sleep(750)
  check(!saw(gg,'MESSAGE_CREATE',hidden.id),'manual stale subscription cannot receive newly private content')

  // Drain baseline markers once before fault injection. This is an explicit bounded
  // operator pass, never a periodic online job and never a resend of message text.
  const reconcile = (api, roomID, failRedis=false) => docker('exec', ...(failRedis ? ['-e','REDIS_ADDR=127.0.0.1:1'] : []), api, '/tmp/reconcile-room','-room',String(roomID),'-max-rows','1000')
  check(/cleared=0/.test(reconcile(ids.GERMANY_API,room.id))&&!gd.closed&&!gg.closed, 'successful ordinary publications leave no room markers and do not reconnect healthy observers')
  const sweep = (api, failRedis=false, maxPages='1000') => docker('exec', ...(failRedis ? ['-e','REDIS_ADDR=127.0.0.1:1'] : []), api, '/tmp/reconcile-messages','-page-size','2','-max-pages',maxPages,'-min-age','0s','-passes','2')
  // Drain conservative markers from other writer paths before checking the ordinary
  // path's no-churn guarantee. Those paths are not yet certified for online sweeps.
  sweep(ids.GERMANY_API)
  gd.ws.close();gg.ws.close()
  await eventually(()=>gd.closed&&gg.closed,'fresh observers after baseline marker drain')
  gd=await connect(D,alice,sp);gg=await connect(G,bob,sp)
  const healthy=await send(D,alice,room.id,{plaintext:'healthy completed publication'})
  await eventually(()=>saw(gg,'MESSAGE_CREATE',healthy.id),'healthy publication delivery')
  await must(G,alice.token,'PATCH',`/rooms/${room.id}/messages/${healthy.id}`,{plaintext:'healthy completed edit'})
  await must(D,alice.token,'DELETE',`/rooms/${room.id}/messages/${healthy.id}`)
  check(/cleared=0/.test(sweep(ids.GERMANY_API))&&!gd.closed&&!gg.closed,'paged full sweeps do not reconnect observers after healthy create, edit and delete')
  let bounded=false
  try { sweep(ids.GERMANY_API,false,'1') } catch { bounded=true }
  check(bounded&&!gd.closed&&!gg.closed,'page budget exhaustion refuses to claim a complete sweep')
  let crashMessage
  for (const operation of ['create','edit','delete']) {
    const region=operation==='edit'?G:D
    const survivor=operation==='edit'?D:G
    const apiID=operation==='edit'?ids.GERMANY_API:ids.DALLAS_API
    const survivorID=operation==='edit'?ids.DALLAS_API:ids.GERMANY_API
    const faultDir=work+'/fault/'+(operation==='edit'?'germany':'dallas')
    for(const file of ['arm','claimed','ready']) fs.rmSync(faultDir+'/'+file,{force:true})
    fs.writeFileSync(faultDir+'/arm',operation+' '+room.id)
    const method={create:'POST',edit:'PATCH',delete:'DELETE'}[operation]
    const path=`/rooms/${room.id}/messages`+(operation==='create'?'':'/'+crashMessage)
    const body=operation==='delete'?undefined:{plaintext:'committed before API death: '+operation}
    // An uncertain mutation is sent ONCE. A failed HTTP response is not permission
    // to retry a POST and duplicate a message.
    const pending=req(region,alice.token,method,path,body).catch(()=>({status:0}))
    await eventually(()=>fs.existsSync(faultDir+'/ready'),operation+' committed barrier')
    const messageID=fs.readFileSync(faultDir+'/ready','utf8').trim()
    if(operation==='create') crashMessage=messageID
    check(messageID===crashMessage&&!saw(gd,{create:'MESSAGE_CREATE',edit:'MESSAGE_UPDATE',delete:'MESSAGE_DELETE'}[operation],messageID)&&!saw(gg,{create:'MESSAGE_CREATE',edit:'MESSAGE_UPDATE',delete:'MESSAGE_DELETE'}[operation],messageID), operation+' saved before either gateway received its event')
    docker('kill','--signal','KILL',apiID)
    const failed=await pending
    check(failed.status===0,operation+' API really died before HTTP acknowledgement')
    const stalePreview=await must(survivor,bob.token,'GET',`/rooms/${room.id}`)
    if(operation==='create'||operation==='delete') check(operation==='create'?String(stalePreview.last_message_id)!==messageID:String(stalePreview.last_message_id)===messageID,operation+' crash leaves a demonstrably stale room preview before recovery')
    const rows=await history(survivor,bob,room.id)
    check(operation==='delete'?!rows.some(m=>String(m.id)===messageID):rows.some(m=>String(m.id)===messageID&&m.plaintext===body.plaintext),operation+' committed state survives through the other region')
    if(operation==='create') {
      let failedClosed=false
      try { sweep(survivorID,true) } catch { failedClosed=true }
      check(failedClosed&&!gd.closed&&!gg.closed,'failed recovery publication retains markers and does not pretend success')
    }
    check(/cleared=[1-9]/.test(sweep(survivorID)),operation+' marker automatically discovered across pages without room ids and recovered through existing scoped publisher')
    await eventually(()=>gd.closed&&gg.closed,operation+' invalidation closes affected sockets')
    const canonical=(await history(survivor,bob,room.id)).map(m=>String(m.id)).sort((a,b)=>BigInt(a)>BigInt(b)?-1:1)[0]??null
    const preview=await must(survivor,bob.token,'GET',`/rooms/${room.id}`)
    check((preview.last_message_id==null?null:String(preview.last_message_id))===canonical,operation+' recovery repairs room last-message state from surviving history')
    check(/cleared=0/.test(sweep(survivorID)),operation+' recovery rerun is a no-op after conditional marker clear')
    gd=await connect(D,alice,sp);gg=await connect(G,bob,sp)
    const readyRoom=(gg.ready.space_rooms?.[sp]||[]).find(r=>String(r.id)===String(room.id))
    check(readyRoom&&(readyRoom.last_message_id==null?null:String(readyRoom.last_message_id))===canonical,operation+' fresh READY carries the repaired unread/preview pointer')
    check(!sockets.some(g=>g.events.some(e=>e.type==='ROOM_STATE_INVALIDATE')),'internal recovery control never reaches client content frames: '+operation)
    const refreshed=await history(survivor,bob,room.id)
    check(operation==='delete'?!refreshed.some(m=>String(m.id)===messageID):refreshed.some(m=>String(m.id)===messageID&&m.plaintext===body.plaintext),operation+' reconnect reloads canonical history')
    docker('start',apiID)
    await eventually(async()=>{try{return (await req(region,alice.token,'GET','/users/@me')).status===200}catch{return false}},'killed API restarts after node lease expiry',90000)
  }

  // Private-room projection uses the shared room pointer, not stale per-person
  // preview copies. Ciphertext stays opaque; read cursors/preferences are personal.
  const pmSeed=await send(D,alice,pm.id,{ciphertext:'OPAQUE-PM-SEED',sender_device_id:'1'})
  await must(G,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(pmSeed.id)})
  await must(G,bob.token,'PATCH',`/rooms/${pm.id}/notify-settings`,{muted:true,notify_mode:2})
  const privateList=async(region,user)=>await must(region,user.token,'GET','/rooms')
  const pmIn=rows=>rows.find(r=>String(r.id)===String(pm.id))
  check(String(pmIn(await privateList(G,bob)).last_message_id)===String(pmSeed.id),'healthy encrypted PM sidebar uses canonical room preview')
  let pmCrashID
  for(const operation of ['create','delete']) {
    const faultDir=work+'/fault/dallas'
    for(const file of ['arm','claimed','ready']) fs.rmSync(faultDir+'/'+file,{force:true})
    fs.writeFileSync(faultDir+'/arm',operation+' '+pm.id)
    const path=`/rooms/${pm.id}/messages`+(operation==='create'?'':'/'+pmCrashID)
    const pending=req(D,alice.token,operation==='create'?'POST':'DELETE',path,operation==='create'?{ciphertext:'OPAQUE-PM-CRASH',sender_device_id:'1'}:undefined).catch(()=>({status:0}))
    await eventually(()=>fs.existsSync(faultDir+'/ready'),'PM '+operation+' commit barrier')
    const id=fs.readFileSync(faultDir+'/ready','utf8').trim()
    if(operation==='create') pmCrashID=id
    check(id===pmCrashID,'PM '+operation+' barrier identifies committed mutation')
    docker('kill','--signal','KILL',ids.DALLAS_API)
    check((await pending).status===0,'PM '+operation+' API dies before acknowledgement')
    check(/cleared=[1-9]/.test(sweep(ids.GERMANY_API)),'PM '+operation+' pending marker discovered and recovered')
    await eventually(()=>gd.closed&&gg.closed,'PM recovery invalidates both participant sockets')
    const expected=operation==='create'?pmCrashID:String(pmSeed.id)
    const sidebar=pmIn(await privateList(G,bob))
    check(sidebar&&String(sidebar.last_message_id)===expected&&String(sidebar.last_read_message_id)===String(pmSeed.id)&&sidebar.muted===true&&sidebar.notify_mode===2,'PM '+operation+' sidebar repairs preview while preserving read and notification state')
    const ciphertext=await history(G,bob,pm.id)
    check(!ciphertext.some(m=>m.plaintext)&&ciphertext.some(m=>String(m.id)===String(pmSeed.id)&&m.ciphertext==='OPAQUE-PM-SEED'),'PM '+operation+' recovery keeps ciphertext opaque')
    gd=await connect(D,alice,sp);gg=await connect(G,bob,sp)
    const mine=pmIn(gd.ready.rooms||[]);const theirs=pmIn(gg.ready.rooms||[])
    check(mine&&theirs&&String(mine.last_message_id)===expected&&String(theirs.last_message_id)===expected,'PM '+operation+' both participants receive canonical sidebar pointer in READY')
    check(/cleared=0/.test(sweep(ids.GERMANY_API))&&!gd.closed&&!gg.closed,'PM '+operation+' repeated recovery is a no-op for healthy sockets')
    docker('start',ids.DALLAS_API)
    await eventually(async()=>{try{return (await req(D,alice.token,'GET','/users/@me')).status===200}catch{return false}},'PM writer API restart',90000)
  }
  await must(D,alice.token,'DELETE',`/rooms/${pm.id}/messages/${pmSeed.id}`)
  check(pmIn(await privateList(G,bob)).last_message_id==null,'empty encrypted PM sidebar has no stale preview')
  await must(G,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(BigInt(pmSeed.id)+1000000000n)})
  check(String(pmIn(await privateList(G,bob)).last_read_message_id)===String(pmSeed.id),'empty PM ignores future acknowledgement without advancing cursor')
  const readOne=await send(D,alice,pm.id,{ciphertext:'OPAQUE-READ-ONE',sender_device_id:'1',mentions:[String(bob.id)]})
  const readTwo=await send(G,alice,pm.id,{ciphertext:'OPAQUE-READ-TWO',sender_device_id:'1',mentions:[String(bob.id)]})
  check((pmIn(await privateList(G,bob)).mention_count||0)===2,'encrypted PM mentions increment unread mention badge')
  await must(D,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(readOne.id)})
  const afterPartial=pmIn(await privateList(G,bob))
  check(String(afterPartial.last_read_message_id)===String(readOne.id)&&(afterPartial.mention_count||0)===2,'partial PM acknowledgement advances cursor without clearing unread mentions in newer messages')
  await Promise.all([
    must(D,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(readOne.id)}),
    must(G,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(readTwo.id)})
  ])
  check([await privateList(D,bob),await privateList(G,bob)].every(rows=>{const r=pmIn(rows);return String(r.last_read_message_id)===String(readTwo.id)&&(r.mention_count||0)===0}),'concurrent cross-region PM acknowledgements retain highest cursor and clear mentions in both APIs')
  await must(D,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(readOne.id)})
  const afterStale=pmIn(await privateList(G,bob))
  check(String(afterStale.last_read_message_id)===String(readTwo.id)&&(afterStale.mention_count||0)===0,'later stale PM acknowledgement cannot move persisted cursor or mention baseline backwards')
  // Read publication shares the same-row LWT with private cursor and caught-up
  // mention baseline advancement; push jobs remain separate. Only Bob's sessions reload.
  const readSweep=(api,failRedis=false,maxPages='1000')=>docker('exec',...(failRedis?['-e','REDIS_ADDR=127.0.0.1:1']:[]),api,'/tmp/reconcile-reads','-page-size','2','-max-pages',maxPages,'-min-age','0s','-passes','2')
  const bobD=await connect(D,bob,sp)
  check(/cleared=0/.test(readSweep(ids.GERMANY_API))&&!gd.closed&&!gg.closed&&!bobD.closed,'healthy PM read publications leave no markers or recovery reconnects')
  let readBudgetRefused=false
  try {readSweep(ids.GERMANY_API,false,'1')}catch{readBudgetRefused=true}
  check(readBudgetRefused,'read recovery refuses to claim completion after page budget exhaustion')
  const readThree=await send(G,alice,pm.id,{ciphertext:'OPAQUE-READ-CRASH',sender_device_id:'1',mentions:[String(bob.id)]})
  check((pmIn(await privateList(G,bob)).mention_count||0)===1,'PM mention appears before crashed read acknowledgement')
  const faultDir=work+'/fault/dallas'
  for(const file of ['arm','claimed','ready']) fs.rmSync(faultDir+'/'+file,{force:true})
  fs.writeFileSync(faultDir+'/arm','ack '+pm.id)
  const pendingRead=req(D,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(readThree.id)}).catch(()=>({status:0}))
  await eventually(()=>fs.existsSync(faultDir+'/ready'),'private read cursor commit barrier')
  const afterBarrier=pmIn(await privateList(G,bob))
  check(fs.readFileSync(faultDir+'/ready','utf8').trim()===String(readThree.id)&&String(afterBarrier.last_read_message_id)===String(readThree.id)&&(afterBarrier.mention_count||0)===0,'read cursor, mention baseline and pending publication survive atomically before ACK event or HTTP acknowledgement')
  check(!gg.events.some(e=>e.type==='MESSAGE_ACK'&&String(e.data?.last_read_message_id)===String(readThree.id)),'other session has not received crashed read acknowledgement')
  docker('kill','--signal','KILL',ids.DALLAS_API)
  check((await pendingRead).status===0,'read ACK API dies after cursor commit before HTTP acknowledgement')
  let failedReadPublication=false
  try {readSweep(ids.GERMANY_API,true)}catch{failedReadPublication=true}
  check(failedReadPublication&&!gd.closed&&!gg.closed&&!bobD.closed,'failed read recovery publication leaves sessions and pending marker intact')
  check(/cleared=[1-9]/.test(readSweep(ids.GERMANY_API)),'surviving region discovers pending read publication without account or room ids')
  await eventually(()=>gg.closed&&bobD.closed,'both account sessions reload after read recovery')
  check(!gd.closed,'read recovery does not disconnect the other PM participant')
  check(!sockets.some(g=>g.events.some(e=>e.type==='ROOM_STATE_INVALIDATE')),'personal read recovery control never becomes client content')
  gg=await connect(G,bob,sp)
  const recoveredRead=pmIn(gg.ready.rooms||[])
  check(String(recoveredRead.last_read_message_id)===String(readThree.id)&&(recoveredRead.mention_count||0)===0&&recoveredRead.muted===true&&recoveredRead.notify_mode===2,'read recovery READY uses saved cursor, cleared mention badge and preserved notification settings')
  await must(G,bob.token,'POST',`/rooms/${pm.id}/ack`,{message_id:String(readOne.id)})
  check(/cleared=0/.test(readSweep(ids.GERMANY_API))&&!gd.closed&&!gg.closed,'repeated read recovery and stale ACK cause no reconnect churn')
  docker('start',ids.DALLAS_API)
  await eventually(async()=>{try{return (await req(D,alice.token,'GET','/users/@me')).status===200}catch{return false}},'read writer API restart',90000)
  const expectedRead=readThree.id
  const group=await must(D,alice.token,'POST','/rooms',{recipient_ids:[bob.id],name:'Private recovery group'})
  check(group.e2ee_enabled===true,'group PM encryption default remains enabled')
  await send(D,alice,group.id,{ciphertext:'OPAQUE-GROUP-PM',sender_device_id:'1',mentions:[String(bob.id)]})
  const groupIn=rows=>rows.find(r=>String(r.id)===String(group.id))
  check((groupIn(await privateList(G,bob)).mention_count||0)===1,'group PM mention appears before leave')
  await must(G,bob.token,'DELETE',`/rooms/${group.id}/participants/${bob.id}`)
  await must(D,alice.token,'POST',`/rooms/${group.id}/participants`,{user_id:String(bob.id)})
  check((groupIn(await privateList(G,bob)).mention_count||0)===0,'rejoining group PM seeds mention baseline so pre-leave mentions do not resurface')
  await must(G,bob.token,'DELETE',`/rooms/${group.id}/participants/${bob.id}`)
  sweep(ids.GERMANY_API)
  check(!(await privateList(G,bob)).some(r=>String(r.id)===String(group.id)),'recovery does not restore removed group PM membership')
  check((await req(G,bob.token,'GET',`/rooms/${group.id}/messages`)).status===403,'removed group PM member cannot fetch recovered history')
  check((await req(D,bob.token,'POST',`/rooms/${group.id}/ack`,{message_id:String(readTwo.id)})).status===403,'departed group PM member cannot acknowledge or recreate personal state')
  // Membership reconciliation may close an old socket after removal. Use fresh
  // authorized subscriptions for the independent region-loss checks below.
  gd.ws.close();gg.ws.close()
  await eventually(()=>gd.closed&&gg.closed,'fresh observers after group PM leave')
  gd=await connect(D,alice,sp);gg=await connect(G,bob,sp)
  check(!(gg.ready.rooms||[]).some(r=>String(r.id)===String(group.id)),'fresh READY does not restore departed group PM membership')
  check(String(pmIn(gg.ready.rooms||[]).last_read_message_id)===String(expectedRead),'fresh READY retains monotonic private-room read cursor')

  // Space text-room read cursors, atomic caught-up mention baselines, AckAll and
  // pending read-publication recovery use the same opt-in flag and reconcile-reads.
  const spaceList=async(region,user)=>await must(region,user.token,'GET',`/spaces/${sp}/rooms`)
  const spaceRoomIn=rows=>rows.find(r=>String(r.id)===String(room.id))
  await must(G,bob.token,'PATCH',`/rooms/${room.id}/notify-settings`,{muted:true,notify_mode:2})
  const spOne=await send(D,alice,room.id,{plaintext:`space ping one <@${bob.id}>`})
  const spTwo=await send(G,alice,room.id,{plaintext:`space ping two <@${bob.id}>`})
  check((spaceRoomIn(await spaceList(G,bob)).mention_count||0)===2,'space room mentions increment unread mention badge')
  await must(D,bob.token,'POST',`/rooms/${room.id}/ack`,{message_id:String(spOne.id)})
  const spPartial=spaceRoomIn(await spaceList(G,bob))
  check(String(spPartial.last_read_message_id)===String(spOne.id)&&(spPartial.mention_count||0)===2&&spPartial.muted===true&&spPartial.notify_mode===2,'partial space ACK advances cursor and preserves newer mentions and notification settings')
  await Promise.all([
    must(D,bob.token,'POST',`/rooms/${room.id}/ack`,{message_id:String(spOne.id)}),
    must(G,bob.token,'POST',`/rooms/${room.id}/ack`,{message_id:String(spTwo.id)})
  ])
  check([await spaceList(D,bob),await spaceList(G,bob)].every(rows=>{const r=spaceRoomIn(rows);return String(r.last_read_message_id)===String(spTwo.id)&&(r.mention_count||0)===0}),'concurrent cross-region space ACKs retain highest cursor and clear mentions in both APIs')
  await must(D,bob.token,'POST',`/rooms/${room.id}/ack`,{message_id:String(spOne.id)})
  const spStale=spaceRoomIn(await spaceList(G,bob))
  check(String(spStale.last_read_message_id)===String(spTwo.id)&&(spStale.mention_count||0)===0,'later stale space ACK cannot move cursor or mention baseline backwards')
  const spThree=await send(G,alice,room.id,{plaintext:`space ping crash <@${bob.id}>`})
  check((spaceRoomIn(await spaceList(G,bob)).mention_count||0)===1,'space room mention appears before crashed ACK')
  for(const file of ['arm','claimed','ready']) fs.rmSync(faultDir+'/'+file,{force:true})
  fs.writeFileSync(faultDir+'/arm','ack '+room.id)
  const pendingSpaceRead=req(D,bob.token,'POST',`/rooms/${room.id}/ack`,{message_id:String(spThree.id)}).catch(()=>({status:0}))
  await eventually(()=>fs.existsSync(faultDir+'/ready'),'space read cursor commit barrier')
  const spAfterBarrier=spaceRoomIn(await spaceList(G,bob))
  check(fs.readFileSync(faultDir+'/ready','utf8').trim()===String(spThree.id)&&String(spAfterBarrier.last_read_message_id)===String(spThree.id)&&(spAfterBarrier.mention_count||0)===0,'space read cursor, mention baseline and pending publication survive atomically before HTTP acknowledgement')
  docker('kill','--signal','KILL',ids.DALLAS_API)
  check((await pendingSpaceRead).status===0,'space read ACK API dies after cursor commit before HTTP acknowledgement')
  check(/cleared=[1-9]/.test(readSweep(ids.GERMANY_API)),'surviving region recovers pending space read publication without room or account ids')
  await eventually(()=>gg.closed,'Bob socket reloads after space read recovery')
  check(!gd.closed,'space read recovery does not disconnect other space members')
  gg=await connect(G,bob,sp)
  const spReady=spaceRoomIn(gg.ready.space_rooms?.[sp]||[])
  check(spReady&&String(spReady.last_read_message_id)===String(spThree.id)&&(spReady.mention_count||0)===0&&spReady.muted===true&&spReady.notify_mode===2,'space read recovery READY carries saved cursor, zero mentions and preserved notification settings')
  docker('start',ids.DALLAS_API)
  await eventually(async()=>{try{return (await req(D,alice.token,'GET','/users/@me')).status===200}catch{return false}},'space read writer API restart',90000)
  const spFour=await send(D,alice,room.id,{plaintext:`space ack-all <@${bob.id}>`})
  await must(G,bob.token,'POST',`/spaces/${sp}/ack-all`)
  const spAfterAll=spaceRoomIn(await spaceList(D,bob))
  check(String(spAfterAll.last_read_message_id)===String(spFour.id)&&(spAfterAll.mention_count||0)===0&&/cleared=0/.test(readSweep(ids.GERMANY_API)),'space AckAll advances cursor and baseline cleanly without leaving recovery markers')
  // Scylla SERIAL ID, lease & auth ephemeral state authority: cross-region 2FA + zero Redis keys.
  const mfaUser=await account(D,'mfa_regional')
  const totpSetup=await must(D,mfaUser.token,'POST','/users/@me/2fa/totp/setup')
  check(typeof totpSetup.secret==='string'&&totpSetup.secret.length>=16,'TOTP setup returns secret on Dallas')
  const enableRes=await must(D,mfaUser.token,'POST','/users/@me/2fa/totp/enable',{code:totpCode(totpSetup.secret,-1)})
  check(Array.isArray(enableRes.recovery_codes)&&enableRes.recovery_codes.length>0,'TOTP enable succeeds using step-1 code')
  const loginChallenge=await must(D,null,'POST','/auth/login',{email:'mfa_regional@example.com',password:'Regional-fixture-Password1!'})
  check(loginChallenge.mfa_required===true&&typeof loginChallenge.mfa_token==='string'&&loginChallenge.mfa_token.length>0,'Dallas login issues Scylla-backed pending MFA token')
  const currentCode=totpCode(totpSetup.secret,0)
  const crossRegionMFA=await must(G,null,'POST','/auth/2fa/totp',{mfa_token:loginChallenge.mfa_token,code:currentCode})
  check(typeof crossRegionMFA.token==='string'&&crossRegionMFA.token.length>0,'Germany completes Dallas-issued pending MFA login via Scylla auth state')
  const replayChallenge=await must(G,null,'POST','/auth/login',{email:'mfa_regional@example.com',password:'Regional-fixture-Password1!'})
  const replayRes=await req(D,null,'POST','/auth/2fa/totp',{mfa_token:replayChallenge.mfa_token,code:currentCode})
  check(replayRes.status===400||replayRes.status===401,'Dallas rejects cross-region TOTP code replay via Scylla SERIAL guard')
  const redisSnowflakeKeys=redisKeys('regionalapp:cluster:snowflake*')
  check(redisSnowflakeKeys==='','Scylla ID authority creates no Redis snowflake lease or clock keys')
  const redisLeaseKeys=redisKeys('regionalapp:cluster:job:*')+redisKeys('regionalapp:cluster:lease:*')+redisKeys('fed:nonce:*')
  check(redisLeaseKeys==='','Scylla lease authority creates no Redis job-claim, lease or federation-nonce keys')
  const redisAuthStateKeys=['regionalapp:mfa:*','regionalapp:webauthn:*','regionalapp:sso:*','regionalapp:captcha:spent:*','regionalapp:email:*'].map(p=>redisKeys(p)).join('')
  check(redisAuthStateKeys==='','Scylla auth state authority creates no Redis MFA, WebAuthn, SSO, captcha or email-token keys')
  // Global Scylla SERIAL security rate limit (split across Dallas and Germany: 5 + 5 = 10 allowed, 11th & 12th -> 429).
  const rlStatuses=[]
  for(let i=0;i<5;i++){rlStatuses.push((await req(D,null,'GET','/instance/invites/doesnotexist/check')).status);rlStatuses.push((await req(G,null,'GET','/instance/invites/doesnotexist/check')).status)}
  check(rlStatuses.every(st=>st!==429),'global security rate limiter admits 10 requests split across Dallas and Germany')
  const rlOverD=await req(D,null,'GET','/instance/invites/doesnotexist/check')
  const rlOverG=await req(G,null,'GET','/instance/invites/doesnotexist/check')
  check(rlOverD.status===429&&rlOverG.status===429,'global security rate limiter enforces 429 across both Dallas and Germany once budget is spent')
  // Cross-region gateway connection cap (STARGATE_MAX_CONNS_PER_USER=4): 2 Dallas + 2 Germany admitted, 5th refused, release frees slot.
  const capD1=await connect(D,mfaUser,null), capD2=await connect(D,mfaUser,null), capG1=await connect(G,mfaUser,null), capG2=await connect(G,mfaUser,null)
  let overCapRejected=false
  try{const extra=await connect(G,mfaUser,null);extra.ws.close()}catch{overCapRejected=true}
  check(overCapRejected,'cross-region gateway connection cap refuses 5th socket when 2 Dallas + 2 Germany sockets are active')
  capD1.ws.close()
  await eventually(()=>capD1.closed,'Dallas socket close releases Scylla connection slot')
  await sleep(300)
  const capG3=await connect(G,mfaUser,null)
  check(Boolean(capG3.ready),'closing a Dallas socket frees a Scylla connection slot for Germany')
  for(const s of [capD2,capG1,capG2,capG3]){clearInterval(s.heartbeat);try{s.ws.close()}catch{}}
  const redisConnCapKeys=redisKeys('regionalapp:presence:node:*:conns')
  check(redisConnCapKeys==='','Scylla connection cap creates no Redis per-node connection counter keys')
  // Regional LiveKit voice routing authority (REGIONAL_SCYLLA_VOICE_ROUTING=true):
  // Dallas places the room, Germany joins the SAME SFU, empty release allows fresh placement on Germany.
  const voiceRoom=await must(D,alice.token,'POST',`/spaces/${sp}/rooms`,{name:'regional-voice',type:4})
  const vjDallas=await must(D,alice.token,'POST',`/rooms/${voiceRoom.id}/voice/join`,{})
  check(vjDallas.url==='ws://dallas-lk.regional.test'&&typeof vjDallas.token==='string'&&vjDallas.token.length>20,'Dallas voice join places room on Dallas LiveKit via Scylla SERIAL router')
  const vjGermanyShared=await must(G,bob.token,'POST',`/rooms/${voiceRoom.id}/voice/join`,{})
  check(vjGermanyShared.url==='ws://dallas-lk.regional.test'&&typeof vjGermanyShared.token==='string'&&vjGermanyShared.token.length>20,'Germany voice join shares Dallas LiveKit placement without split-brain')
  await must(D,alice.token,'POST','/voice/leave')
  await must(G,bob.token,'POST','/voice/leave')
  const vjGermanyFresh=await must(G,bob.token,'POST',`/rooms/${voiceRoom.id}/voice/join`,{})
  check(vjGermanyFresh.url==='ws://germany-lk.regional.test','after empty release, Germany voice join places room freshly on Germany LiveKit')
  const vjDallasShared=await must(D,alice.token,'POST',`/rooms/${voiceRoom.id}/voice/join`,{})
  check(vjDallasShared.url==='ws://germany-lk.regional.test','Dallas voice join shares Germany LiveKit placement')
  await must(D,alice.token,'POST','/voice/leave')
  await must(G,bob.token,'POST','/voice/leave')
  check(((BigInt(spFour.id)>>12n)&1023n)===101n&&((BigInt(spTwo.id)>>12n)&1023n)===102n,'regional APIs issue Scylla-backed snowflakes with their own fenced node IDs')

  // Independent regional Redis per DC: stopping ALL of Dallas (API, gateway, Scylla AND Dallas Redis)
  // leaves Germany completely operational, and vice versa.
  docker('stop','--time','1',ids.DALLAS_GATEWAY,ids.DALLAS_API,ids.DALLAS_DB,ids.DALLAS_REDIS)
  await eventually(()=>gd.closed,'Dallas socket closes on regional stop')
  check(String(pmIn(await privateList(G,bob)).last_read_message_id)===String(expectedRead),'Germany retains acknowledged PM read cursor without Dallas')
  const survived=await send(G,alice,room.id,{plaintext:'acknowledged without Dallas'})
  await eventually(()=>saw(gg,'MESSAGE_CREATE',survived.id),'Germany gateway without Dallas')
  check((await history(G,bob,room.id)).some(m=>String(m.id)===String(survived.id)),'Germany writes, reads and delivers real messages without Dallas API/gateway/database/Redis')
  docker('start',ids.DALLAS_REDIS,ids.DALLAS_DB)
  await eventually(()=>{try{return docker('exec',ids.DALLAS_REDIS,'redis-cli','ping').includes('PONG')}catch{return false}},'Dallas Redis recovery',30000)
  const dallasDBIP=docker('inspect','--format','{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}',ids.DALLAS_DB)
  await eventually(()=>{try{return docker('exec',ids.DALLAS_DB,'cqlsh',dallasDBIP,'-e','SELECT data_center FROM system.local;').includes('dallas')}catch{return false}},'Dallas database recovery',120000)
  docker('start',ids.DALLAS_API,ids.DALLAS_GATEWAY)
  await ready(D)
  await eventually(async()=>{try{return (await req(D,alice.token,'GET','/users/@me')).status===200}catch{return false}},'Dallas API recovery',90000)
  check((await history(D,alice,room.id)).some(m=>String(m.id)===String(survived.id)),'returning Dallas coordinator reads survivor-acknowledged message')
  gd=await connect(D,alice,sp)
  docker('stop','--time','1',ids.GERMANY_GATEWAY,ids.GERMANY_API,ids.GERMANY_DB,ids.GERMANY_REDIS)
  const reverse=await send(D,alice,room.id,{plaintext:'acknowledged without Germany'})
  await eventually(()=>saw(gd,'MESSAGE_CREATE',reverse.id),'Dallas gateway without Germany')
  check((await history(D,alice,room.id)).some(m=>String(m.id)===String(reverse.id)),'Dallas writes, reads and delivers real messages without Germany API/gateway/database/Redis')
  outcome={result:'PASS',checks,production_changed:false,scope:'one instance; two regional API/gateway/Redis pairs (zero shared Redis); three Scylla DCs; global QUORUM/SERIAL; Scylla SERIAL snowflake ID authority, job-claim/lease/federation-nonce authority, auth ephemeral state authority, global security rate-limit authority, cross-region gateway connection-cap authority, regional LiveKit voice routing authority, and durable Scylla cross-region gateway event bus (zero Redis ID/lease/nonce/MFA/SSO/captcha/email-token/conns keys); same-row message markers, revision-checked local space and private room previews with personal-state preservation, monotonic private and space read cursors with atomic caught-up mention baselines, AckAll and rejoin baseline seeding, exact pending read-publication recovery, exact normal completion and finite paged sweeps without room ids; real API SIGKILL after create/edit/delete/ack commits; full Dallas (API+gateway+Scylla+Redis) and full Germany (API+gateway+Scylla+Redis) regional loss survival'}
} catch(error) {
  outcome={result:'FAIL',checks,error:String(error.message),production_changed:false}
  throw error
} finally {
  for(const g of sockets){clearInterval(g.heartbeat);try{g.ws.close()}catch{}}
  fs.writeFileSync(work+'/app-result.json',JSON.stringify(outcome,null,2)+'\n')
}
