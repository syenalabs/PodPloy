document.getElementById('login-form').addEventListener('submit', async (e) => {
  e.preventDefault(); const f=new FormData(e.currentTarget); const err=document.getElementById('login-error'); err.textContent='Signing in…';
  try { const r=await fetch('/api/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({username:f.get('username'),password:f.get('password')})}); const j=await r.json(); if(!r.ok) throw new Error(j.error||'Sign in failed'); location.href='/'; }
  catch(ex){err.textContent=ex.message;}
});
