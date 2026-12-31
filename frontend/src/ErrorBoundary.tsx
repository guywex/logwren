import { Component, type ReactNode } from "react";

interface Props {
  /** Tries again when this changes. */
  resetKey: string;
  fallback: ReactNode;
  children: ReactNode;
}

interface State {
  failed: boolean;
  resetKey?: string;
}

/** Shows the fallback if a child cannot be drawn, instead of an empty page. */
export class ErrorBoundary extends Component<Props, State> {
  state: State = { failed: false };

  static getDerivedStateFromError(): Partial<State> {
    return { failed: true };
  }

  static getDerivedStateFromProps({ resetKey }: Props, state: State): State | null {
    return resetKey === state.resetKey ? null : { failed: false, resetKey };
  }

  render() {
    return this.state.failed ? this.props.fallback : this.props.children;
  }
}
