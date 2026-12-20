import { describe, expect, it } from 'vitest'
import { readFileSync } from 'node:fs'

// The text of a source file with every run of whitespace, line breaks included, as one space.
const read = (rel: string) =>
  readFileSync(new URL(rel, import.meta.url), 'utf-8').replace(/\s+/g, ' ')

// Every form that creates a workload offers the switch for the workspace the workload goes to,
// sends it with the form, and fills it back on Clone/Resume from the workload detail. A form with
// a Resume action keeps the value of the workload it resumes. The Infera page uses the Dynamo form.
// Columns: the form, the attributes of its switch, the line that fills the value from the detail,
// and the value a new workload starts with where the form itself declares it.
// The path of the form a page creates its workloads with.
const form = (page: string) => `../../pages/${page}/Components/AddDialog.vue`
const MODEL = 'v-model="form.dockerInPod"'
const TARGET = ':workspace-id="targetWorkspaceId"'
const KEEP = ':keep="isResume"'
const FILL = 'form.dockerInPod = dockerInPodOf(res)'
const forms: Array<[string, string, string, boolean?]> = [
  [form('Training'), `${MODEL} ${TARGET}`, FILL, false],
  [form('TorchFT'), `${MODEL} ${TARGET}`, FILL, false],
  [form('Monarch'), `${MODEL} ${TARGET}`, FILL, false],
  [form('RayJob'), `${MODEL} ${TARGET}`, FILL, false],
  [form('Infer'), `${MODEL} ${TARGET} ${KEEP}`, FILL, false],
  [form('Authoring'), `${MODEL} ${TARGET} ${KEEP}`, FILL, false],
  [form('CICD'), `${MODEL} ${TARGET} ${KEEP} cicd`, FILL, true],
  [form('Atom'), `v-if="!isEdit" ${MODEL} ${KEEP}`, FILL],
  [form('SGLangRouter'), `v-if="!isEdit" ${MODEL} ${KEEP}`, FILL],
  [form('Dynamo'), `${MODEL} ${KEEP}`, 'next.dockerInPod = dockerInPodOf(detail)'],
]

describe('Docker in Pod field wiring', () => {
  for (const [file, attrs, fill, startsOn] of forms) {
    describe(file, () => {
      const src = read(file)

      it('renders the switch for the target workspace', () => {
        expect(src).toContain(`<DockerInPodField ${attrs} />`)
      })

      it('starts with the default of the page and keeps the value on Clone/Resume', () => {
        if (startsOn !== undefined) expect(src).toContain(` dockerInPod: ${startsOn},`)
        expect(src).toContain(fill)
      })
    })
  }

  it('keeps the value when a workload is resumed from its detail page', () => {
    expect(read('../../composables/useWorkloadDetail.ts')).toContain(
      'payload.dockerInPod = dockerInPodOf(detail)',
    )
  })
})
