import type { NeoLogRecord } from '@/lib/api/types'

export interface LogActionHint {
  title: string
  actionLabel: string
  to: string
}

/**
 * 根据日志所属板块与正文关键字，生成可直达处置的配置/排查入口，避免用户面对报错只能乾看或清空。
 */
export function resolveLogTroubleshootingHint(rec: NeoLogRecord): LogActionHint | null {
  const scope = (rec.scope || '').toLowerCase()
  const msg = (rec.msg || rec.message || '').toLowerCase()
  const fieldsText = rec.fields ? JSON.stringify(rec.fields).toLowerCase() : ''
  const combined = `${msg} ${fieldsText}`

  if (
    combined.includes('permission denied') ||
    combined.includes('/media/strm') ||
    combined.includes('strm')
  ) {
    return {
      title: '本地 STRM 写入权限或路径投影异常，可在 STRM 工作台核对根目录与巡检自愈。',
      actionLabel: '前往 STRM 维护',
      to: '/cloud?tab=strm',
    }
  }

  if (
    combined.includes('u139') ||
    combined.includes('cloud139') ||
    combined.includes('移动云盘') ||
    combined.includes('yun.139')
  ) {
    return {
      title: '移动云盘（u139）授权或接口调用异常，请检查云盘凭据有效期与连接状态。',
      actionLabel: '检查移动云盘',
      to: '/cloud?tab=cloud139',
    }
  }

  if (
    combined.includes('guangya') ||
    combined.includes('guangyapan') ||
    combined.includes('光鸭云盘') ||
    combined.includes('光鸭')
  ) {
    return {
      title: '光鸭云盘（guangya）授权或接口调用异常，请重新扫码授权或检查连接状态。',
      actionLabel: '检查光鸭云盘',
      to: '/cloud',
    }
  }

  if (
    scope === 'cloudgdrive' ||
    combined.includes('gdrive') ||
    combined.includes('cloudgdrive') ||
    combined.includes('google drive') ||
    combined.includes('oauth2.googleapis') ||
    combined.includes('www.googleapis.com/drive') ||
    combined.includes('service account')
  ) {
    return {
      title: 'Google Drive（gdrive）授权、代理链路或 SA 配额池异常，请检查网络代理配置、OAuth 2.0 授权或 SA 密钥状态。',
      actionLabel: '检查 Google Drive',
      to: '/cloud',
    }
  }

  if (
    combined.includes('115') ||
    combined.includes('refresh_token') ||
    combined.includes('pick_code') ||
    combined.includes('40140137') ||
    combined.includes('cloudguard') ||
    combined.includes('lifeevent')
  ) {
    return {
      title: '115 网盘授权或风控状态异常，请检查 OpenAPI / Cookie 通道状态并确认风控冷却。',
      actionLabel: '检查 115 通道',
      to: '/cloud?tab=cloud115',
    }
  }

  if (scope === 'cloud115' || scope === 'cloud139' || scope === 'cloudguangya' || scope === 'cloudgdrive') {
    return {
      title: '云盘通道授权、同步或风控状态异常，请检查 115 / 移动云盘 / 光鸭云盘 / Google Drive 连接状态与 STRM 配置。',
      actionLabel: '检查云盘工作台',
      to: '/cloud',
    }
  }

  if (scope === 'mediaproxy' || combined.includes('mediaproxy') || combined.includes('302') || combined.includes('neowarp')) {
    return {
      title: 'Neo-Warp 302 反代请求异常，建议检查上游 Emby/Jellyfin 地址与直链预热参数。',
      actionLabel: '检查 302 反代',
      to: '/cloud?tab=neowarp',
    }
  }

  if (
    scope === 'download' ||
    combined.includes('qbittorrent') ||
    combined.includes('transmission') ||
    combined.includes('403 forbidden')
  ) {
    return {
      title: '下载器连接或鉴权失败（常见于主机地址、账号密码变更或路径映射不一致）。',
      actionLabel: '检查下载器配置',
      to: '/settings?tab=system&section=sec-system-downloaders',
    }
  }

  if (
    combined.includes('站点') ||
    combined.includes('cookie') ||
    combined.includes('代理') ||
    combined.includes('proxy') ||
    combined.includes('cloudflare') ||
    scope === 'search'
  ) {
    return {
      title: '站点请求或代理链路受阻，可在站点管理测试连通性与更新 Cookie。',
      actionLabel: '检查站点与代理',
      to: '/sites',
    }
  }

  if (scope === 'mediaserver' || combined.includes('emby') || combined.includes('plex') || combined.includes('jellyfin') || combined.includes('ugreen') || combined.includes('绿联')) {
    return {
      title: '媒体服务器连通或刷新失败，请检查媒体服主机地址、账号密码或 API Key。',
      actionLabel: '检查媒体服务器',
      to: '/settings?tab=system&section=sec-system-mediaservers',
    }
  }

  if (scope === 'notification' || combined.includes('telegram') || combined.includes('推送')) {
    return {
      title: '消息通知发送受阻，请确认推送开关、代理出口与 Bot 凭据配置。',
      actionLabel: '检查通知渠道',
      to: '/settings?tab=notification',
    }
  }

  if (scope === 'transfer' || scope === 'metadata') {
    return {
      title: '识别或整理环节异常，可检查目录整理规则或前往媒体整理台重试。',
      actionLabel: '前往媒体整理',
      to: '/history',
    }
  }

  if (scope === 'subscribe') {
    return {
      title: '订阅追更处理遇到异常，可查看订阅规则与站点绑定配置。',
      actionLabel: '查看订阅列表',
      to: '/subscribe/tv',
    }
  }

  if (scope === 'workflow') {
    return {
      title: '工作流节点执行异常，建议检查流程编排与节点参数。',
      actionLabel: '打开工作流',
      to: '/workflows',
    }
  }

  return null
}
