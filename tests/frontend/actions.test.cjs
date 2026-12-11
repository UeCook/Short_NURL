const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const test = require('node:test');

function actions() {
  const calls = [], toasts = [], confirmations = [], pending = [];
  const inputs = {
    '#urlInput': {value:'https://8.8.8.8/target'}, '#codeInput': {value:''},
    '#createKeyInput': {value:'su_create'}, '#manageKeyInput': {value:'su_manage'},
    '#createBtn': {disabled:false, textContent:'创建短链'},
  };
  const source = fs.readFileSync(path.join(__dirname, '../../frontend/app.js'), 'utf8');
  const context = {
    document: {readyState:'loading', addEventListener(){}, querySelector(selector){return inputs[selector];}},
    calls, toasts, confirmations, pending,
  };
  vm.runInNewContext(source.replace(/\}\)\(\);\s*$/, `
    apiPost = function(endpoint, body) {
      calls.push({endpoint:endpoint, body:body});
      return new Promise(function(resolve, reject) {pending.push({resolve:resolve, reject:reject});});
    };
    showToast = function(message) {toasts.push(message);};
    showConfirm = function() {return new Promise(function(resolve) {confirmations.push(resolve);});};
    showSuccessView = function() {};
    refreshManageData = function() {return Promise.resolve(true);};
    getTTL = function() {return 0;};
    globalThis.create = handleCreate;
    globalThis.remove = handleDelete;
  })();`), context);
  return {context, inputs, calls, toasts, confirmations, pending};
}

test('create submits once while pending and allows retry after failure', async () => {
  const f=actions(), event={preventDefault(){}};
  f.context.create(event);
  f.context.create(event);
  assert.equal(f.calls.length, 1);
  f.pending[0].reject({message:'temporary failure'});
  await new Promise(resolve=>setImmediate(resolve));
  assert.equal(f.inputs['#createBtn'].disabled, false);
  f.context.create(event);
  assert.equal(f.calls.length, 2);
  f.pending[1].resolve({short_url:'https://short.example/abc',synced:true});
  await new Promise(resolve=>setImmediate(resolve));
});

test('clearing the management key cancels a pending deletion confirmation', async () => {
  const f=actions();
  f.context.remove('abcd');
  f.inputs['#manageKeyInput'].value='';
  f.confirmations[0](true);
  await new Promise(resolve=>setImmediate(resolve));
  assert.equal(f.calls.length, 0);
  assert.ok(f.toasts.includes('请输入 API Key'));
  f.inputs['#manageKeyInput'].value='su_new';
  f.context.remove('abcd');
  assert.equal(f.confirmations.length, 2, 'canceled deletion must release its in-flight flag');
  f.confirmations[1](false);
});

test('deletion uses the current management key when confirmation completes', async () => {
  const f=actions();
  f.context.remove('abcd');
  f.inputs['#manageKeyInput'].value='su_new';
  f.confirmations[0](true);
  await new Promise(resolve=>setImmediate(resolve));
  assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0].body.key, 'su_new');
  f.pending[0].resolve({ok:true,synced:true});
  await new Promise(resolve=>setImmediate(resolve));
});
