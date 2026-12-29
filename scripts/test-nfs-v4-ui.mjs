// Disposable Core browser acceptance. Never print credentials or Playwright errors.
import { createRequire } from 'node:module'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { randomUUID } from 'node:crypto'

let stage = 'validate environment'
function check(condition) {
  if (!condition) throw new Error('acceptance check failed')
}

async function main() {
  const origin = process.env.IR_TEST_ORIGIN ?? ''
  const core = process.env.IR_TEST_CORE_DIR
  const server = process.env.IR_NFS_SERVER
  const kdc = process.env.IR_NFS_KDC
  const username = process.env.IR_NFS_PRINCIPAL
  const exported = process.env.IR_NFS_STRICT_EXPORT
  check(/^http:\/\/127\.0\.0\.1:\d+$/.test(origin))
  check(core && server && kdc && username && exported?.startsWith('/'))
  check(process.env.IR_NFS_PASSWORD_FILE)
  const password = readFileSync(process.env.IR_NFS_PASSWORD_FILE, 'utf8').replace(/\r?\n$/, '')
  check(password.length > 0)
  const cookies = (process.env.IR_TEST_COOKIE ?? '').split(';').map(part => {
    const index = part.indexOf('=')
    check(index > 0)
    const name = part.slice(0, index).trim()
    return { name, value: part.slice(index + 1).trim(), url: origin, sameSite: 'Lax', httpOnly: name === 'ir_session' }
  })
  check(cookies.map(cookie => cookie.name).sort().join(',') === 'ir_csrf,ir_session')
  const require = createRequire(resolve(core, 'web/package.json'))
  const { chromium } = require('@playwright/test')
  stage = 'launch Chromium'
  const browser = await chromium.launch({
    headless: true,
    env: { HOME: process.env.HOME, PATH: process.env.PATH, LANG: 'C.UTF-8', TMPDIR: '/tmp' },
  })
  process.stdout.write('Chromium ' + browser.version() + '\n')
  stage = 'create isolated browser context'
  try {
    const context = await browser.newContext({ locale: 'en-US' })
    stage = 'apply temporary owner session'
    await context.addCookies(cookies)
    stage = 'open authenticated tab'
    const page = await context.newPage()
    page.setDefaultTimeout(30_000)
    const prefix = origin + '/api/runtime/storage/instances'
    const matches = (response, url, method) => response.url() === url && response.request().method() === method
    const field = (scope, key) => scope.locator('[id$="-' + key + '"]')
    const name = 'NFS Kerberos acceptance ' + randomUUID()
    stage = 'open storage locations'
    await page.goto(origin + '/storage/locations', { waitUntil: 'domcontentloaded' })
    stage = 'add instance'
    await page.getByRole('button', { name: /^(Add instance|인스턴스 추가)$/ }).click()
    await page.getByLabel(/^(Display name|표시 이름)$/).fill(name)
    stage = 'select NFS provider'
    await page.getByLabel(/^Storage provider$/i).selectOption('nfs')
    const create = page.getByRole('button', { name: /^(Create storage instance|저장소 인스턴스 만들기)$/ })
    const form = page.locator('form').filter({ has: create })
    stage = 'check NFS defaults'
    check(JSON.parse(await field(form, 'version').inputValue()) === '3')
    check(JSON.parse(await field(form, 'security').inputValue()) === 'sys')
    stage = 'fill NFSv4 Kerberos settings'
    await field(form, 'server').fill(server)
    await field(form, 'export').fill(exported)
    await field(form, 'version').selectOption({ value: JSON.stringify('4.0') })
    await field(form, 'security').selectOption({ value: JSON.stringify('krb5p') })
    await field(form, 'username').fill(username)
    await field(form, 'kdc').fill(kdc)
    check(await field(form, 'password').getAttribute('type') === 'password')
    await field(form, 'password').fill(password)
    stage = 'create NFS instance'
    const [created] = await Promise.all([
      page.waitForResponse(response => matches(response, prefix, 'POST')),
      create.click(),
    ])
    check(created.ok())
    const submitted = created.request().postDataJSON()
    check(submitted.provider_id === 'nfs' && submitted.display_name === name)
    check(submitted.values.version === '4.0' && submitted.values.security === 'krb5p')
    check(submitted.values.username === username && submitted.values.kdc === kdc)
    check(!Object.hasOwn(submitted.values, 'password') && submitted.secrets.password === password)
    const instance = await created.json()
    check(/^si_[0-9a-f]{32}$/.test(instance.id) && instance.provider_id === 'nfs')
    const url = prefix + '/' + instance.id
    const card = page.locator('section').filter({ has: page.getByRole('heading', { name, exact: true }) }).last()
    stage = 'check saved configuration hides password'
    const configResponse = await context.request.get(url + '/config')
    check(configResponse.ok())
    const config = await configResponse.json()
    check(config.configured_secrets.includes('password') && !Object.hasOwn(config.values, 'password'))
    check(!JSON.stringify(config).includes(password))
    await card.getByRole('heading', { name, exact: true }).waitFor()
    check(await field(card, 'password').inputValue() === '')
    stage = 'probe Kerberos connection'
    const probe = async () => {
      const [response] = await Promise.all([
        page.waitForResponse(res => matches(res, url + '/probe', 'POST')),
        card.getByRole('button', { name: /^(Check connection|연결 검사)$/ }).click(),
      ])
      check(response.ok())
    }
    await probe()
    stage = 'save edit without reentering password'
    // Mark a non-secret field dirty while preserving its original value.
    await field(card, 'server').fill(server + 'x')
    await field(card, 'server').fill(server)
    const [saved] = await Promise.all([
      page.waitForResponse(response => matches(response, url + '/config', 'PUT')),
      card.getByRole('button', { name: /^(Save new configuration|새 설정 저장)$/ }).click(),
    ])
    check(saved.ok())
    const update = saved.request().postDataJSON()
    check(!Object.hasOwn(update.secrets ?? {}, 'password') && !Object.hasOwn(update.values, 'password'))
    const after = await saved.json()
    check(after.configured_secrets.includes('password') && !JSON.stringify(after).includes(password))
    stage = 'probe with retained Kerberos password'
    await probe()
    stage = 'activate empty Kerberos archive through the web UI'
    await card.getByRole('button', { name: /^(Activate as default storage|기본 저장소로 활성화)$/ }).click()
    const [activated] = await Promise.all([
      page.waitForResponse(res => matches(res, url + '/activate', 'POST')),
      page.getByRole('dialog').getByRole('button', { name: /^(Confirm activation|확인 후 활성화)$/ }).click(),
    ])
    check(activated.ok())
    const status = await activated.json()
    check(status.primary.provider_id === 'nfs' && status.primary.instance_id === instance.id &&
      status.primary.state === 'ready' && !JSON.stringify(status).includes(password))
    stage = 'check active generation after reload'
    await page.reload({ waitUntil: 'domcontentloaded' })
    await card.getByRole('heading', { name, exact: true }).waitFor()
    check(await field(card, 'password').inputValue() === '')
    const current = await context.request.get(origin + '/api/runtime/storage/provider')
    check(current.ok() && (await current.json()).primary.instance_id === instance.id)
    process.stdout.write('Core UI secret masking, retained credential, krb5p probes and generation activation passed\n')
    await context.close()
  } finally {
    await browser.close()
  }
}

main().catch((err) => {
  // Only output fixed categories. Errors can contain form input and tokens.
  const text = String(err?.message).toLowerCase()
  for (const reason of ['not found', 'timeout', 'executable doesn', 'missing dependencies', 'permission denied',
                        'strict mode', 'not installed', 'closed', 'dbus', 'launch', 'invalid', 'selectoption', 'json']) {
    if (text.includes(reason)) process.stderr.write('Browser diagnostic: ' + reason + '\n')
  }
  process.stderr.write('NFSv4 browser acceptance failed during ' + stage + '\n')
  process.exitCode = 1
})
