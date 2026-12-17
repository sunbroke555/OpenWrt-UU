"""Build a self-contained, offline preview of the console's game controls."""
from pathlib import Path

root = Path(__file__).resolve().parent.parent
page = (root / 'console/games.html').read_text()
adapter = """
el('preview').hidden=false
document.querySelectorAll('[data-console-link]').forEach(n=>n.remove())
const bl=el('brandLink');if(bl){bl.removeAttribute('href');bl.style.pointerEvents='none'}
document.title='离线预览 · 游戏加速'
function mockDevice(id,name,suffix,titles,active='',online=true,extra={}){
 const routes=[]
 for(const [i,game] of titles.entries()){
  for(const [j,[region,server]] of [['日本','自动选择'],['日本','东京'],['日本','大阪'],['中国香港','自动选择'],['美国','西部']].entries()){
   routes.push({id:id+'-'+i+'-'+j,game,region,server})
  }
 }
 return {id,name,ip:'192.0.2.'+suffix,online,active,revision:'1',routes,...extra}
}
const demo={limit:2,routerSn:'openwrt-main',refreshInterval:30,
 routers:[{sn:'openwrt-main',name:'OpenWrt 主路由',type:'openwrt',version:'v14.14.4',active:true,current:true},{sn:'openwrt-study',name:'书房旁路由',type:'openwrt',version:'v14.14.4',active:true,current:false}],
 membership:{nickname:'UU玩家',vip:'yes',active:true,expireTime:1817263343000,remainSeconds:19775441,maxDevices:2,maxAutoAcc:2},
 devices:[
  mockDevice('sw','Switch',10,['斯普拉遁 涂击队','马力欧卡丁车 8 豪华版','集合啦！动物森友会','任天堂明星大乱斗'],'sw-0-0',true,{platform:'switch',detectedPlatform:'switch',accDuration:4325,hasDuration:true,autoAcc:true,favorite:true,gameMeta:{'斯普拉遁 涂击队':{letter:'S',hot:98,useCount:5,lastUsed:1797516000,search:'splatoon;splt;spu'},'马力欧卡丁车 8 豪华版':{letter:'M',hot:90,useCount:3,lastUsed:1797515000,search:'mario kart 8;mk8;maliou'},'集合啦！动物森友会':{letter:'J',hot:85,useCount:1,lastUsed:1797514000,search:'animal crossing;acnh;dongsen'},'任天堂明星大乱斗':{letter:'R',hot:80,search:'smash bros;ssbu;daluandou'}},accDetail:{nodeId:'jp-tyo-01',lineId:'line-ec-tyo',nodeName:'日本东京01',lineName:'华东-东京专线',scoreName:'最优',rtt:42,loss:0,natType:'A',deviceToRouter:2,routerToAcc:18,accToGame:22}}),
  mockDevice('ps','PlayStation 5',11,['怪物猎人 荒野','街头霸王 6','艾尔登法环'],'',true,{platform:'ps5',detectedPlatform:'ps5'}),
  mockDevice('xb','Xbox Series X',12,['极限竞速 地平线 5','光环 无限'],'',true,{platform:'xboxx',detectedPlatform:'xboxx'}),
  mockDevice('deck','Steam Deck',13,['星露谷物语'], '',false,{platform:'steam_deck',detectedPlatform:'steam_deck'})
 ]}
saveAccount=async payload=>{
 if(payload?.action==='send-code')return {status:'ok'}
 if(payload?.action==='favorite'){
  const d=demo.devices.find(x=>x.id===payload.device)
  if(d)d.favorite=Boolean(payload.enabled)
  demo.devices.sort((a,b)=>Number(Boolean(b.favorite))-Number(Boolean(a.favorite)))
 }else if(payload?.action==='auto-acc'){
  const d=demo.devices.find(x=>x.id===payload.device)
  if(d)d.autoAcc=Boolean(payload.enabled)
 }else if(payload?.action==='switch-router'){
  demo.routerSn=payload.routerSn
  for(const r of demo.routers)r.current=r.sn===demo.routerSn
 }else if(payload?.action==='refresh-latency'){
  const d=demo.devices.find(x=>x.id===payload.device)
  if(d&&d.accDetail)d.accDetail.rtt=38+Math.floor(Math.random()*8)
 }else if(payload?.action==='list-nodes'){
  return {nodes:[
   {id:'jp-tyo-01',lineId:'line-ec-tyo',name:'日本东京01',lineName:'华东-东京专线',latency:42,loss:0},
   {id:'jp-osa-02',lineId:'line-ec-osa',name:'日本大阪02',lineName:'华东-大阪专线',latency:49,loss:0},
   {id:'hk-01',lineId:'line-sc-hk',name:'中国香港01',lineName:'华南-香港直连',latency:34,loss:0},
   {id:'us-la-03',lineId:'line-us-la',name:'美西洛杉矶03',lineName:'沪美专线',latency:142,loss:0}
  ]}
 }else if(payload?.action==='switch-node'){
  const d=demo.devices.find(x=>x.id===payload.device)
  if(d&&d.accDetail){
   if(payload.autoNode){d.accDetail.nodeId='jp-tyo-01';d.accDetail.nodeName='日本东京01';d.accDetail.rtt=42}
   else{d.accDetail.nodeId=payload.nodeId;d.accDetail.nodeName=payload.nodeId==='hk-01'?'中国香港01':payload.nodeId==='jp-osa-02'?'日本大阪02':'美西洛杉矶03';d.accDetail.rtt=payload.nodeId==='hk-01'?34:payload.nodeId==='jp-osa-02'?49:142}
  }
 }else if(payload?.action==='rename-device'){
  const d=demo.devices.find(x=>x.id===payload.device)
  if(d&&payload.name)d.name=payload.name
 }else if(payload?.action==='set-device-type'){
  const d=demo.devices.find(x=>x.id===payload.device)
  if(d)d.platform=payload.platform==='auto'?d.detectedPlatform:payload.platform
 }
 return JSON.parse(JSON.stringify(demo))
}
exchange=async command=>{
 if(command){
  const d=demo.devices.find(d=>d.id===command.device)
  if(!d||d.revision!==command.revision)throw Error('主机状态已变化，请刷新')
  if(command.action==='start'&&demo.devices.filter(x=>x.active).length>=demo.limit)throw Error('已达加速上限')
  if(command.action!=='stop'&&(!d.online||!d.routes.some(r=>r.id===command.route)))throw Error('设备或区服不可用')
  d.active=command.route
  if(command.action!=='stop'){
   const picked=d.routes.find(r=>r.id===command.route)
   if(picked){
    d.gameMeta=d.gameMeta||{}
    const cur=d.gameMeta[picked.game]||{}
    cur.useCount=(cur.useCount||0)+1
    cur.lastUsed=Math.floor(Date.now()/1000)
    d.gameMeta[picked.game]=cur
   }
  }
  d.accDuration=command.action==='stop'?0:1
  d.revision=String(Number(d.revision)+1)
 }
 return JSON.parse(JSON.stringify(demo))
}
"""
assert page.count('// PREVIEW_ADAPTER') == 1
# Remove the production transport, including every URL, from the offline copy.
page = page[:page.index('async function exchange(')] + 'let exchange,saveAccount;\n' + adapter + page.split('// PREVIEW_ADAPTER')[1]
page = page.replace('<meta charset="utf-8">', '''<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none';style-src 'unsafe-inline';script-src 'unsafe-inline';base-uri 'none';form-action 'none'">''')
out = root / 'dist/game-control-preview.html'
out.parent.mkdir(exist_ok=True)
out.write_text(page)
print(out)
