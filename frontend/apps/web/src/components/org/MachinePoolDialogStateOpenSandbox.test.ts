import { expect, it } from 'vitest'

import { machinePool } from '@/test/fixtures'

import {
  machinePoolConnectionCheckRequest,
  machinePoolCreateRequest,
  machinePoolFormAfterProviderChange,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { machinePoolFormValid } from './machinePoolValidation'

it('creates and edits an OpenSandbox image pool with a self-hosted API URL', () => {
  const values = {
    ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'opensandbox'),
    name: 'opensandbox-pool',
    image: ' omnara/agent:latest ',
    providerScope: 'http://127.0.0.1:8080',
    maxMachines: '3',
    secretId: 'sec_opensandbox',
  }
  expect(machinePoolFormValid(values)).toBe(true)
  expect(machinePoolCreateRequest(values)).toMatchObject({
    provider: 'opensandbox',
    provider_config: { api_base_url: 'http://127.0.0.1:8080' },
    default_machine_provider_options: { image: 'omnara/agent:latest' },
    default_machine_cpu: 2,
    default_machine_memory_mb: 4096,
    max_total_cpu: 6,
    max_total_memory_mb: 12288,
    max_machine_cpu: 2,
    max_machine_memory_mb: 4096,
  })

  const pool = machinePool({
    provider: 'opensandbox',
    provider_auth_secret_id: 'sec_opensandbox',
    provider_config: {
      api_base_url: 'http://127.0.0.1:8080/v1',
      endpoint_scheme: 'http',
      allowed_images: ['*'],
    },
    default_machine_cpu: 2,
    default_machine_memory_mb: 4096,
    default_machine_provider_options: {
      image: 'omnara/agent:latest',
      startup_script: 'echo ready',
    },
    max_total_cpu: 6,
    max_total_memory_mb: 12288,
    max_machine_cpu: 2,
    max_machine_memory_mb: 4096,
  })
  const form = machinePoolFormFromPool(pool)
  if (!form) throw new Error('Expected OpenSandbox pool form')
  expect(form).toMatchObject({
    providerScope: 'http://127.0.0.1:8080/v1',
    image: 'omnara/agent:latest',
    cpu: '2',
    memoryGb: '4',
  })

  const moved = {
    ...form,
    providerScope: 'https://opensandbox.example.com',
    image: 'omnara/other:latest',
  }
  const update = machinePoolUpdateRequest(pool, moved)
  expect(update.provider_config).toEqual({
    api_base_url: 'https://opensandbox.example.com',
    // Advanced keys are not editable in the dialog and must survive an update.
    endpoint_scheme: 'http',
    allowed_images: ['*'],
  })
  expect(update.default_machine_provider_options).toEqual({
    image: 'omnara/other:latest',
    startup_script: 'echo ready',
  })

  expect(machinePoolConnectionCheckRequest(form, pool.provider_config)).toMatchObject({
    provider: 'opensandbox',
    provider_auth_secret_id: 'sec_opensandbox',
    provider_config: pool.provider_config,
  })
})

it('requires the OpenSandbox API URL and an image', () => {
  const values = {
    ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'opensandbox'),
    name: 'opensandbox-pool',
    maxMachines: '3',
    secretId: 'sec_opensandbox',
  }
  expect(machinePoolFormValid(values)).toBe(false)

  expect(machinePoolFormValid({ ...values, providerScope: 'http://127.0.0.1:8080' })).toBe(false)

  expect(
    machinePoolFormValid({
      ...values,
      providerScope: 'http://127.0.0.1:8080',
      image: 'omnara/agent:latest',
    }),
  ).toBe(true)
})
