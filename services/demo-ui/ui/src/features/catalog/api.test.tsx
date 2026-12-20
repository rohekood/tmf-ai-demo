import { describe, it, expect, vi } from 'vitest'
import { renderHook, waitFor, act } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn(), put: vi.fn(), delete: vi.fn() },
}))

import { apiClient } from '../../api/client'
import * as api from './api'

// Each resource follows the same REST shape, so we table-test them.
const resources = [
    { name: 'catalogs', key: api.CATALOGS_KEY, list: api.useCatalogs, one: api.useCatalog, create: api.useCreateCatalog, update: api.useCatalogUpdate, del: api.useCatalogDelete },
    { name: 'categories', key: api.CATEGORIES_KEY, list: api.useCategories, one: api.useCategory, create: api.useCreateCategory, update: api.useUpdateCategory, del: api.useDeleteCategory },
    { name: 'specifications', key: api.SPECS_KEY, list: api.useSpecifications, one: api.useSpecification, create: api.useCreateSpecification, update: api.useUpdateSpecification, del: api.useDeleteSpecification },
    { name: 'offerings', key: api.OFFERINGS_KEY, list: api.useOfferings, one: api.useOffering, create: api.useCreateOffering, update: api.useUpdateOffering, del: api.useDeleteOffering },
]

describe.each(resources)('catalog api: $name', ({ name, key, list, one, create, update, del }) => {
    it('lists', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [{ id: '1' }] })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => list(), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual([{ id: '1' }]))
        expect(apiClient.get).toHaveBeenCalledWith(`/api/${name}`)
    })

    it('fetches one, disabled without id', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { id: '1' } })
        const { wrapper } = createQueryWrapper()
        renderHook(() => one(undefined), { wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()
        const { result } = renderHook(() => one('1'), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ id: '1' }))
        expect(apiClient.get).toHaveBeenCalledWith(`/api/${name}/1`)
    })

    it('creates and invalidates the list', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { id: '1' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const spy = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => create(), { wrapper })
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        await act(async () => { await (result.current as any).mutateAsync({ name: 'x' }) })
        expect(apiClient.post).toHaveBeenCalledWith(`/api/${name}`, { name: 'x' })
        expect(spy).toHaveBeenCalledWith({ queryKey: [key] })
    })

    it('updates with id and payload', async () => {
        vi.mocked(apiClient.put).mockResolvedValue({ data: { id: '1' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const spy = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => update(), { wrapper })
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        await act(async () => { await (result.current as any).mutateAsync({ id: '1', payload: { name: 'y' } }) })
        expect(apiClient.put).toHaveBeenCalledWith(`/api/${name}/1`, { name: 'y' })
        expect(spy).toHaveBeenCalledWith({ queryKey: [key] })
    })

    it('deletes', async () => {
        vi.mocked(apiClient.delete).mockResolvedValue({})
        const { wrapper, queryClient } = createQueryWrapper()
        const spy = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => del(), { wrapper })
        await act(async () => { await result.current.mutateAsync('1') })
        expect(apiClient.delete).toHaveBeenCalledWith(`/api/${name}/1`)
        expect(spy).toHaveBeenCalledWith({ queryKey: [key] })
    })
})

describe('useUpdateSpecification', () => {
    it('also seeds the single-item cache', async () => {
        vi.mocked(apiClient.put).mockResolvedValue({ data: { id: '1', name: 'z' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const { result } = renderHook(() => api.useUpdateSpecification(), { wrapper })
        await act(async () => { await result.current.mutateAsync({ id: '1', payload: {} }) })
        expect(queryClient.getQueryData([api.SPECS_KEY, '1'])).toEqual({ id: '1', name: 'z' })
    })
})
