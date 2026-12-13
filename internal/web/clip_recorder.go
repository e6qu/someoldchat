package web

// One dialog is shared by the channel and thread composers. Its listeners
// belong to a single opening. Each new source invalidates pending requests,
// including permissions granted after the user has cancelled.
const clipRecorderScript = `
var clipDialog=doc.getElementById('clip-recorder');
function supportedClipMime(kind){
  var choices=kind==='video'?['video/webm;codecs=vp9,opus','video/webm;codecs=vp8,opus','video/mp4']:['audio/webm;codecs=opus','audio/webm','audio/mp4','audio/ogg;codecs=opus'];
  return choices.find(function(type){return !MediaRecorder.isTypeSupported||MediaRecorder.isTypeSupported(type)})||'';
}
function startClip(kind,trigger,clipOwner){
  if(!clipDialog||clipDialog.open||!clipOwner)return;
  var menu=trigger.closest('details.composer-menu');
  if(menu){menu.open=false;trigger=menu.querySelector('summary')}
  if(!window.MediaRecorder||!navigator.mediaDevices||!navigator.mediaDevices.getUserMedia){
    clipOwner.showError('This browser cannot record clips. Attach an audio or video file instead.');
    return;
  }
  var video=kind==='video', devices=navigator.mediaDevices;
  var status=doc.getElementById('clip-recorder-status'),preview=doc.getElementById('clip-recorder-preview');
  var camera=doc.getElementById('clip-camera'),screen=doc.getElementById('clip-screen');
  var cameraInput=doc.getElementById('clip-video-input'),micInput=doc.getElementById('clip-audio-input');
  var sources=doc.getElementById('clip-sources'),inputs=doc.getElementById('clip-devices');
  var record=doc.getElementById('clip-record'),stop=doc.getElementById('clip-recorder-stop');
  var mute=doc.getElementById('clip-mute'),timer=doc.getElementById('clip-time');
  var generation=0,stream=null,clipRecorder=null,elapsed,limit,sharing=false,muted=false;
  var events=new AbortController();
  function listen(node,type,callback){node.addEventListener(type,callback,{signal:events.signal})}
  function release(media){if(media)media.getTracks().forEach(function(track){track.stop()})}
  function reset(){
    generation++;
    window.clearTimeout(limit);
    window.clearInterval(elapsed);
    if(clipRecorder&&clipRecorder.state!=='inactive')clipRecorder.stop();
    clipRecorder=null;
    release(stream);
    stream=null;
    preview.srcObject=null;
    preview.hidden=timer.hidden=stop.hidden=mute.hidden=true;
    record.disabled=true;
  }
  function finish(message){
    reset();
    events.abort();
    clipDialog.close();
    if(trigger&&doc.contains(trigger))trigger.focus();
    if(message)clipOwner.showError(message);
  }
  function cancel(){finish('')}
  function fail(message){
    if(!video){finish(message);return}
    reset();
    sources.hidden=inputs.hidden=record.hidden=false;
    camera.setAttribute('aria-pressed','false');
    screen.setAttribute('aria-pressed','false');
    status.textContent=message;
    camera.focus();
  }
  function updateMic(){
    if(stream)stream.getAudioTracks().forEach(function(track){track.enabled=!muted});
    mute.textContent=muted?'Unmute':'Mute';
    mute.setAttribute('aria-label',muted?'Unmute microphone':'Mute microphone');
  }
  function recordClip(){
    if(!stream||clipRecorder||!stream.active)return;
    var current=generation,chunks=[],mime=supportedClipMime(kind);
    try{
      clipRecorder=new MediaRecorder(stream,mime?{mimeType:mime}:undefined);
      listen(clipRecorder,'dataavailable',function(event){if(event.data&&event.data.size)chunks.push(event.data)});
      listen(clipRecorder,'error',function(){if(current===generation)finish('The clip recording failed. No attachment was added.')});
      listen(clipRecorder,'stop',function(){
        if(current!==generation)return;
        if(!chunks.length){finish('The recording was empty. Try recording again.');return}
        var type=clipRecorder.mimeType||chunks[0].type||mime;
        var ext=type.indexOf('mp4')!==-1?'mp4':type.indexOf('ogg')!==-1?'ogg':'webm';
        var name=kind+'-clip-'+new Date().toISOString().replace(/[:.]/g,'-')+'.'+ext;
        var file=new File(chunks,name,{type:type});
        finish('');
        if(clipOwner.stageFiles([file]))announce((video?'Video':'Audio')+' clip staged. Add a message or send when ready.');
      });
      clipRecorder.start(1000);
    }catch(error){finish('Recording could not start in this browser. Attach an audio or video file instead.');return}
    sources.hidden=inputs.hidden=record.hidden=true;
    timer.hidden=stop.hidden=false;
    status.textContent='Recording '+kind+'. Clips can be up to five minutes long.';
    stop.focus();
    var start=Date.now();
    function tick(){
      var seconds=Math.min(300,Math.floor((Date.now()-start)/1000));
      timer.textContent=Math.floor(seconds/60)+':'+String(seconds%60).padStart(2,'0')+' / 5:00';
    }
    tick();
    elapsed=window.setInterval(tick,1000);
    limit=window.setTimeout(function(){announce('Five-minute clip limit reached.');stopRecording()},300000);
  }
  function stopRecording(){if(clipRecorder&&clipRecorder.state!=='inactive')clipRecorder.stop()}
  function populate(select,kind,label,list){
    var value=select.value;
    select.replaceChildren(new Option('Default '+label,''));
    list.filter(function(item){return item.kind===kind&&item.deviceId&&item.deviceId!=='default'}).forEach(function(item,index){
      select.add(new Option(item.label||label+' '+(index+1),item.deviceId));
    });
    if(value&&Array.from(select.options).some(function(option){return option.value===value}))select.value=value;
  }
  async function listDevices(current){
    if(!video||!devices.enumerateDevices)return;
    var list;
    try{list=await devices.enumerateDevices()}catch(error){return}
    if(current!==generation)return;
    populate(cameraInput,'videoinput','camera',list);
    populate(micInput,'audioinput','microphone',list);
  }
  function constraint(select){return select.value?{deviceId:{exact:select.value}}:true}
  async function capture(display){
    reset();
    var current=generation;
    sharing=display;
    cameraInput.parentElement.hidden=display;
    camera.setAttribute('aria-pressed',String(!display));
    screen.setAttribute('aria-pressed',String(display));
    status.textContent=display?'Select a screen or window to share.':video?'Requesting camera and microphone access…':'Requesting microphone access…';
    try{
      if(display){
        var displayStream=await devices.getDisplayMedia({video:true,audio:false});
        if(current!==generation){release(displayStream);return}
        stream=displayStream;
        listen(stream.getVideoTracks()[0],'ended',function(){
          if(current!==generation)return;
          if(clipRecorder)stopRecording();else fail('Screen sharing ended. Choose a source to try again.');
        });
      }
      var media=await navigator.mediaDevices.getUserMedia({video:video&&!display?constraint(cameraInput):false,audio:constraint(micInput)});
      if(current!==generation){release(media);return}
      if(display)media.getAudioTracks().forEach(function(track){stream.addTrack(track)});
      else stream=media;
      updateMic();
      if(!video){recordClip();return}
      listDevices(current);
      preview.hidden=false;
      preview.srcObject=stream;
      await preview.play();
      if(current!==generation)return;
      mute.hidden=record.disabled=false;
      status.textContent='Preview only. Select Record when you’re ready.';
    }catch(error){
      if(current!==generation)return;
      fail(error.name==='NotAllowedError'||error.name==='SecurityError'?'Access was cancelled or denied. Allow access or attach a file instead.':'This source is unavailable. Try another device or attach a file.');
    }
  }
  doc.getElementById('clip-recorder-title').textContent=video?'Record a video clip':'Record an audio clip';
  reset();
  sources.hidden=inputs.hidden=record.hidden=!video;
  cameraInput.parentElement.hidden=false;
  screen.hidden=!devices.getDisplayMedia;
  screen.setAttribute('aria-pressed','false');
  camera.setAttribute('aria-pressed','false');
  populate(cameraInput,'videoinput','camera',[]);
  populate(micInput,'audioinput','microphone',[]);
  listen(camera,'click',function(){capture(false)});
  listen(screen,'click',function(){capture(true)});
  listen(inputs,'change',function(){if(stream)capture(sharing)});
  listen(mute,'click',function(){muted=!muted;updateMic()});
  listen(record,'click',recordClip);
  listen(stop,'click',stopRecording);
  listen(doc.getElementById('clip-recorder-cancel'),'click',cancel);
  listen(clipDialog,'cancel',function(event){event.preventDefault();cancel()});
  listen(clipDialog,'close',cancel);
  listen(window,'pagehide',cancel);
  status.textContent=screen.hidden?'Choose Camera to preview your video.':'Choose your camera or share a window or screen.';
  clipDialog.showModal();
  if(video)listDevices(generation);else capture(false);
}
`
