/**
 * affectUI 全量 75 项免费开源物料统一导出桥（全部锁定 Clean 风格）：
 * - 51 个 Clean UI 组件
 * - 4 项核心动效（shimmer-loader / number-ticker / text-reveal / grid-background）
 * - 18 项动态插画（illustrations/*）
 * - 2 项展示区块（logo-marquee-clean / testimonial-wall-clean）
 *
 * 注意：与既有 @/design-system 同名原语（Button/Badge/Select/Switch/Checkbox/Dialog/Tooltip/Popover/
 * DropdownMenu/SegmentedControl/NumberInput/EmptyState/Skeleton/CodeBlock）在各自桥接文件中提供无损兼容层，
 * 同时在此以 Aui* 前缀暴露原始无包裹组件供新界面按需直连。
 */

// ==================== 51 个 Clean UI 组件 ====================
export { Avatar, AvatarGroup, type AvatarProps, type AvatarGroupProps } from '@/components/ui/avatar-clean'
export { Badge as AuiBadge, type BadgeProps as AuiBadgeProps, type BadgeTone as AuiBadgeTone } from '@/components/ui/badge-clean'
export { Breadcrumb, type BreadcrumbProps, type BreadcrumbItem } from '@/components/ui/breadcrumb-clean'
export { Button as AuiButton, type ButtonProps as AuiButtonProps } from '@/components/ui/button-clean'
export {
  Card,
  CardHeader,
  CardContent,
  CardFooter,
  type CardProps,
  type CardHeaderProps,
  type CardContentProps,
  type CardFooterProps,
} from '@/components/ui/card-clean'
export { ChangeSummary, type ChangeSummaryProps } from '@/components/ui/change-summary-clean'
export { Checkbox as AuiCheckbox, type CheckboxProps as AuiCheckboxProps } from '@/components/ui/checkbox-clean'
export { CodeBlock as AuiCodeBlock, type CodeBlockProps as AuiCodeBlockProps } from '@/components/ui/code-block-clean'
export { ColorPicker, ColorPickerPanel, type ColorPickerProps, type ColorPickerPanelProps } from '@/components/ui/color-picker-clean'
export { CommentThread, AssistantMark, type CommentThreadProps } from '@/components/ui/comment-thread-clean'
export { ContextMenu, type ContextMenuProps } from '@/components/ui/context-menu-clean'
export { DatePicker, type DatePickerProps } from '@/components/ui/date-picker-clean'
export { DecisionInbox, type DecisionInboxProps } from '@/components/ui/decision-inbox-clean'
export {
  Dialog as AuiDialog,
  AlertDialog as AuiAlertDialog,
  type DialogProps as AuiDialogProps,
  type AlertDialogProps as AuiAlertDialogProps,
} from '@/components/ui/dialog-clean'
export {
  DropdownMenu as AuiDropdownMenu,
  type DropdownMenuProps as AuiDropdownMenuProps,
  type DropdownMenuItem as AuiDropdownMenuItem,
} from '@/components/ui/dropdown-menu-clean'
export { EmailDraft, type EmailDraftProps } from '@/components/ui/email-draft-clean'
export { EmptyState as AuiEmptyState, type EmptyStateProps as AuiEmptyStateProps } from '@/components/ui/empty-state-clean'
export { FilterMenu, type FilterMenuProps, type FilterGroup, type FilterOption } from '@/components/ui/filter-menu-clean'
export { FormField, type FormFieldProps, type FormFieldControlProps } from '@/components/ui/form-field-clean'
export { HoverCard, type HoverCardProps } from '@/components/ui/hover-card-clean'
export { IconButton, type IconButtonProps } from '@/components/ui/icon-button-clean'
export { Kbd, type KbdProps, type KbdPlatform } from '@/components/ui/kbd-clean'
export { MessageActions, MessageText, type MessageActionsProps } from '@/components/ui/message-actions-clean'
export { NotificationStack, type NotificationStackProps, type Notice, type NoticePattern } from '@/components/ui/notification-stack-clean'
export { NumberInput as AuiNumberInput, type NumberInputProps as AuiNumberInputProps } from '@/components/ui/number-input-clean'
export { OtpInput, type OtpInputProps } from '@/components/ui/otp-input-clean'
export { Pagination, type PaginationProps } from '@/components/ui/pagination-clean'
export { Popover as AuiPopover, type PopoverProps as AuiPopoverProps } from '@/components/ui/popover-clean'
export {
  ProfileMenu,
  SettingsIcon,
  LanguageIcon,
  DocsIcon,
  AppsIcon,
  LogoutIcon,
  type ProfileMenuProps,
} from '@/components/ui/profile-menu-clean'
export { ProgressTracker, type ProgressTrackerProps } from '@/components/ui/progress-tracker-clean'
export { Rating, type RatingProps } from '@/components/ui/rating-clean'
export { ReactionBar, type ReactionBarProps } from '@/components/ui/reaction-bar-clean'
export {
  ResizablePanelGroup,
  ResizablePanel,
  ResizableHandle,
  type ResizablePanelGroupProps,
  type ResizablePanelProps,
  type ResizableHandleProps,
} from '@/components/ui/resizable-clean'
export { ScrollArea, type ScrollAreaProps } from '@/components/ui/scroll-area-clean'
export {
  SegmentedControl as AuiSegmentedControl,
  type SegmentedControlProps as AuiSegmentedControlProps,
  type SegmentOption as AuiSegmentOption,
} from '@/components/ui/segmented-control-clean'
export {
  Select as AuiSelect,
  type SelectProps as AuiSelectProps,
  type SelectOption as AuiSelectOption,
} from '@/components/ui/select-clean'
export { Separator, type SeparatorProps } from '@/components/ui/separator-clean'
export {
  Skeleton as AuiSkeleton,
  Loading,
  type SkeletonProps as AuiSkeletonProps,
  type LoadingProps,
} from '@/components/ui/skeleton-clean'
export { SmartRecommendation, type SmartRecommendationProps } from '@/components/ui/smart-recommendation-clean'
export { Spinner, type SpinnerProps } from '@/components/ui/spinner-clean'
export { Switch as AuiSwitch, type SwitchProps as AuiSwitchProps } from '@/components/ui/switch-clean'
export { TagInput, type TagInputProps } from '@/components/ui/tag-input-clean'
export { TextArea as AuiTextArea, type TextAreaProps as AuiTextAreaProps } from '@/components/ui/text-area-clean'
export { TextField as AuiTextField, type TextFieldProps as AuiTextFieldProps } from '@/components/ui/text-field-clean'
export { ThinkingLoader, type ThinkingLoaderProps } from '@/components/ui/thinking-loader-clean'
export { TimePicker, type TimePickerProps } from '@/components/ui/time-picker-clean'
export { TipsPanel, type TipsPanelProps } from '@/components/ui/tips-panel-clean'
export { ToggleGroup, type ToggleGroupProps, type ToggleGroupItem } from '@/components/ui/toggle-group-clean'
export { ToolCallCard, ToolCallGroup, type ToolCallCardProps, type ToolCallGroupProps } from '@/components/ui/tool-call-card-clean'
export { Tooltip as AuiTooltip, type TooltipProps as AuiTooltipProps } from '@/components/ui/tooltip-clean'
export { TreeView, type TreeViewProps, type TreeNode } from '@/components/ui/tree-view-clean'

// ==================== 4 项核心动效（motion/*） ====================
export { GridBackground } from '@/components/ui/grid-background'
export { NumberTicker } from '@/components/ui/number-ticker'
export { Skeleton as ShimmerSkeleton, ShimmerText, type ShimmerTextProps } from '@/components/ui/shimmer-loader'
export { TextReveal } from '@/components/ui/text-reveal'

// ==================== 2 项展示区块（blocks/*） ====================
export { LogoMarquee } from '@/components/ui/logo-marquee-clean'
export { TestimonialWall } from '@/components/ui/testimonial-wall-clean'

// ==================== 18 项动态插画（illustrations/*） ====================
export { AgentTeam } from '@/components/ui/agent-team'
export { CoverFlow } from '@/components/ui/cover-flow'
export { EmptyCalendar } from '@/components/ui/empty-calendar'
export { EnrichmentOrbit } from '@/components/ui/enrichment-orbit'
export { FrostCloud } from '@/components/ui/frost-cloud'
export { GhostedChat } from '@/components/ui/ghosted-chat'
export { GlowCloud } from '@/components/ui/glow-cloud'
export { IntegrationBeam } from '@/components/ui/integration-beam'
export { IntegrationGrid } from '@/components/ui/integration-grid'
export { LayerStack } from '@/components/ui/layer-stack'
export { LeadSourcing } from '@/components/ui/lead-sourcing'
export { LogoCluster } from '@/components/ui/logo-cluster'
export { ModelOrbit } from '@/components/ui/model-orbit'
export { ModelWheel, defaultModels } from '@/components/ui/model-wheel'
export { RegionDach } from '@/components/ui/region-dach'
export { SideFolder } from '@/components/ui/side-folder'
export { TabOverload } from '@/components/ui/tab-overload'
export { TeamInvite } from '@/components/ui/team-invite'
