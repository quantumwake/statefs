import React from 'react'

// Keeps a rendering failure in one panel (e.g. the graph) from taking down the
// whole dashboard.
export default class ErrorBoundary extends React.Component {
  constructor(props) {
    super(props)
    this.state = { error: null }
  }
  static getDerivedStateFromError(error) {
    return { error }
  }
  render() {
    if (this.state.error) {
      return (
        <div className="flex h-full items-center justify-center border border-midnight-border bg-midnight-base p-6 text-sm text-midnight-danger-bright">
          {this.props.label || 'panel'} failed to render: {String(this.state.error.message || this.state.error)}
        </div>
      )
    }
    return this.props.children
  }
}
