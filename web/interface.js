'use strict';
// Inline symbols inherit the foreground colour in dark and active states.
function icon(name) {
  const paths = {
    home:'M3 10 12 3l9 7v9a2 2 0 0 1-2 2h-5v-7h-4v7H5a2 2 0 0 1-2-2z',
    link:'M10 13a5 5 0 0 0 7 .4l3-3a5 5 0 0 0-7-7l-1.8 1.8M14 11a5 5 0 0 0-7-.4l-3 3a5 5 0 1 0 7 7l1.8-1.8',
    history:'M3 4v6h6M3.5 10a9 9 0 1 1 1 7M12 7v5l3 2',
    heart:'M12 21 3.7 13a6 6 0 0 1 8.3-8.6A6 6 0 0 1 20.3 13z',
    download:'M12 3v12m-5-5 5 5 5-5M4 15v4q0 2 2 2h12q2 0 2-2v-4',
    layers:'m12 3 10 5-10 5L2 8zM2 12l10 5 10-5M2 16l10 5 10-5',
    settings:'m10 2-.6 2.4-2 .9-2.3-.9L2.5 9l1.9 1.7v2.6L2.5 15l2.6 4.6 2.3-.9 2 .9L10 22h4l.6-2.4 2-.9 2.3.9 2.6-4.6-1.9-1.7v-2.6L21.5 9l-2.6-4.6-2.3.9-2-.9L14 2zM15.4 12a3.4 3.4 0 1 0-6.8 0 3.4 3.4 0 1 0 6.8 0',
    search:'M18 10.5a7.5 7.5 0 1 1-15 0 7.5 7.5 0 1 1 15 0M16 16l5 5',
    sliders:'M3 7h4m4 0h10M3 17h10m4 0h4M11 7a2 2 0 1 0-4 0 2 2 0 1 0 4 0M17 17a2 2 0 1 0-4 0 2 2 0 1 0 4 0',
    pip:'M21 9V5a1 1 0 0 0-1-1H4a1 1 0 0 0-1 1v14a1 1 0 0 0 1 1h5M12 12h10v8H12zM6 7l3 3M9 7v3H6',
    play:'M6 4q0-2 2-1l13 8q1 1 0 2L8 21q-2 1-2-1z',
    file:'M5 4q0-2 2-2h7l5 5v13q0 2-2 2H7q-2 0-2-2zM14 2v6h5M12 18v-7m-3 3 3-3 3 3',
    rss:'M4 4a16 16 0 0 1 16 16M4 10a10 10 0 0 1 10 10M7 18.5a1.5 1.5 0 1 1-3 0 1.5 1.5 0 1 1 3 0',
    folder:'M2 6q0-2 2-2h5l3 3h8q2 0 2 2v9q0 2-2 2H4q-2 0-2-2zM2 10h20',
    cloud:'M6 17a4.5 4.5 0 0 1-1-9 7.5 7.5 0 0 1 14 1 4 4 0 0 1-1 8M12 11v10m-4-4 4 4 4-4',
    next:'m9 5 7 7-7 7',back:'m15 5-7 7 7 7',plus:'M4 12h16M12 4v16',
    refresh:'M20 10a8 8 0 1 0-.7 6M20 4v6h-6'
  };
  const ns='http://www.w3.org/2000/svg', svg=document.createElementNS(ns,'svg');
  const path=document.createElementNS(ns,'path');
  svg.setAttribute('viewBox','0 0 24 24');
  svg.setAttribute('class','icon icon-'+name);
  svg.setAttribute('aria-hidden','true');
  path.setAttribute('d',paths[name]);
  svg.append(path);
  return svg;
}
document.querySelectorAll('[data-icon]').forEach(node=>node.replaceWith(icon(node.dataset.icon)));

function showHighlights(items) {
  const picks=items.filter(item=>validImage(item.vod_pic)).slice(0,5);
  $('highlights').hidden=!picks.length;
  if(!picks.length)return;
  function show(index){
    const item=picks[index];
    const url=coverUrl(item.vod_pic,item._sourceKey||source);
    $('heroBackdrop').src=$('heroPoster').src=url;
    $('heroPoster').hidden=false;
    $('heroPoster').onerror=()=>{$('heroPoster').hidden=true;};
    $('heroTag').textContent=[item.vod_year,item.vod_area,item.type_name,item.vod_remarks].filter(Boolean).join(' · ')||sourceName();
    $('heroTitle').textContent=item.vod_name;
    $('heroInfo').textContent=item.vod_actor || item.vod_blurb || '';
    $('heroOpen').onclick=()=>openDetail(item,$('heroOpen'));
    [...$('heroNav').children].forEach((b,i)=>b.setAttribute('aria-pressed',String(i===index)));
  }
  $('heroNav').replaceChildren(...picks.map((item,i)=>{
    const b=el('button');
    b.setAttribute('aria-label',item.vod_name||String(i+1));
    b.onclick=()=>show(i);
    return b;
  }));
  show(0);
}
