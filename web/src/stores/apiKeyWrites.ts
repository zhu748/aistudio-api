import { defineStore } from 'pinia'

// 切走设置页不会取消已发出的写入。只共享提交会话和成功代次，不共享密钥和草稿。
export const useApiKeyWrites = defineStore('apiKeyWrites', {
  state: () => ({ pending: null as number | null, revision: 0 }),
})
